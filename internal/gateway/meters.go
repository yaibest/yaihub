// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// 标签里只放服务和部署的名字。密钥、最终用户、请求编号的取值太多，会把 Prometheus 撑爆。
const (
	labelService    = "service"
	labelDeployment = "deployment"
	resultOK        = "ok"
)

var (
	firstTokenBuckets = []float64{.05, .1, .2, .3, .5, .75, 1, 1.5, 2, 3, 5, 10, 20, 30, 60}
	requestBuckets    = []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 20, 30, 60, 120, 300, 600, 1800}
)

// meters 是网关处理请求的指标。
type meters struct {
	requests, tokens  *prometheus.CounterVec
	first, total      *prometheus.HistogramVec
	services, targets map[string]bool // 上一份快照里的，不在了就删掉它们的序列；只在换快照时用
}

func newMeters() *meters {
	by := []string{labelService, labelDeployment}
	return &meters{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "yaihub_gateway_requests_total", Help: "推理请求数。result 是 ok 或错误代码，status 是状态码的大类；没走到选副本就被拒绝的，deployment 为空"}, append(by, "result", "status")),
		tokens:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "yaihub_gateway_tokens_total", Help: "token 数，direction 是 input 或 output"}, append(by, "direction")),
		first:    prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "yaihub_gateway_first_token_seconds", Help: "流式请求的首 token 延迟", Buckets: firstTokenBuckets}, by),
		total:    prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "yaihub_gateway_request_seconds", Help: "成功的请求从收到到返回完用了多久，不含实时会话", Buckets: requestBuckets}, by),
	}
}

func (m *meters) vectors() []interface {
	prometheus.Collector
	DeletePartialMatch(prometheus.Labels) int
} {
	return []interface {
		prometheus.Collector
		DeletePartialMatch(prometheus.Labels) int
	}{m.requests, m.tokens, m.first, m.total}
}

// keep 删掉已经不存在的服务和部署的序列。
func (m *meters) keep(c *config, deployments map[string]bool) {
	services := map[string]bool{}
	for k := range c.services {
		services[k] = true
	}
	for label, x := range map[string][2]map[string]bool{labelService: {m.services, services}, labelDeployment: {m.targets, deployments}} {
		for k := range x[0] {
			if !x[1][k] {
				for _, v := range m.vectors() {
					v.DeletePartialMatch(prometheus.Labels{label: k})
				}
			}
		}
	}
	m.services, m.targets = services, deployments
}

// measure 记下这个请求的结果和用时。
func (x *exchange) measure() {
	if x.status == 0 || x.benchmarking() {
		return
	}
	m, dep, result := x.p.meters, "", resultOK
	if x.lease != nil {
		dep = x.lease.deployment
	}
	if x.code != "" {
		result = x.code
	}
	m.requests.WithLabelValues(x.service, dep, result, strconv.Itoa(x.status/100)+"xx").Inc()
	if x.used.in > 0 {
		m.tokens.WithLabelValues(x.service, dep, "input").Add(float64(x.used.in))
	}
	if x.used.out > 0 {
		m.tokens.WithLabelValues(x.service, dep, "output").Add(float64(x.used.out))
	}
	if isUpgrade(x.r) {
		return // 会话开多久由调用方决定
	}
	if x.stream && !x.firstByte.IsZero() {
		m.first.WithLabelValues(x.service, dep).Observe(x.firstByte.Sub(x.start).Seconds())
	}
	if x.code == "" {
		m.total.WithLabelValues(x.service, dep).Observe(x.p.now().Sub(x.start).Seconds())
	}
}

var (
	descInflight  = prometheus.NewDesc("yaihub_gateway_inflight_requests", "正在由副本处理的请求数", []string{labelDeployment}, nil)
	descReplicas  = prometheus.NewDesc("yaihub_gateway_replicas", "快照里的副本数", []string{labelDeployment}, nil)
	descEjected   = prometheus.NewDesc("yaihub_gateway_ejected_replicas", "因为出错暂时不用的副本数", []string{labelDeployment}, nil)
	descSessions  = prometheus.NewDesc("yaihub_gateway_sessions", "实时会话数", []string{labelService}, nil)
	descWaiting   = prometheus.NewDesc("yaihub_gateway_waiting_requests", "在等限流确认名额的请求数", nil, nil)
	descQueued    = prometheus.NewDesc("yaihub_gateway_queued_requests", "副本都满了、在网关里排队的请求数", []string{labelService}, nil)
	descConnected = prometheus.NewDesc("yaihub_gateway_connected", "是否连着控制面", nil, nil)
	descCert      = prometheus.NewDesc("yaihub_gateway_certificate_expiry_timestamp_seconds", "对外证书什么时候到期，没有用证书时没有这一项", nil, nil)
	descBuilt     = prometheus.NewDesc("yaihub_gateway_snapshot_timestamp_seconds", "现在的配置对应控制面什么时候的状态。配置没变时它也会前移，停住不动就是收不到新配置了", nil, nil)
)

// Describe 实现 prometheus.Collector。
func (l *link) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descInflight, descReplicas, descEjected, descSessions, descWaiting, descQueued, descConnected, descCert, descBuilt} {
		ch <- d
	}
}

// Collect 在抓取时读当前的状态。
func (l *link) Collect(ch chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	for name, x := range l.proxy.bal.loads() {
		gauge(descInflight, float64(x.inflight), name)
		gauge(descReplicas, float64(x.replicas), name)
		gauge(descEjected, float64(x.ejected), name)
	}
	_, services := l.proxy.sessions.counts()
	for name, n := range services {
		gauge(descSessions, float64(n), name)
	}
	gauge(descWaiting, float64(l.proxy.limits.waiting.Load()))
	for name, n := range l.proxy.bal.waiting(l.proxy.cfg.Load().ordered) {
		gauge(descQueued, float64(n), name)
	}
	up := 0.0
	if l.connected() {
		up = 1
	}
	gauge(descConnected, up)
	if l.cert != nil {
		gauge(descCert, float64(l.cert.current.Load().Leaf.NotAfter.Unix()))
	}
	if at := l.built.Load(); at > 0 {
		gauge(descBuilt, float64(at)/float64(time.Second/time.Millisecond))
	}
}
