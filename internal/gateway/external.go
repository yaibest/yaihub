// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// 外部来源：把请求转给别人的模型服务，规则见设计 17“外部来源”。
//
// 数据会离开公司，所以能不能发在选目标之前就定好，不能发的不会出现在可选的目标里，连接也不会建立。
// 其余的和部署一样：每个外部来源当成只有一个副本的部署，选副本、摘除、计数都用同一套。

const (
	formatAnthropic = "anthropic"
	// anthropicVersion 是调用方没写接口版本时用的。
	anthropicVersion = "2023-06-01"
	// statusOverloaded 是 Anthropic 接口表示忙不过来的状态码，和 503 一个意思。
	statusOverloaded = 529
	codeExternal     = "external_refused"
)

// externalPaths 是外部来源支持的接口，按格式。
var externalPaths = map[string][]string{
	"openai":        slices.Concat(catalog.EndpointPaths["chat"], catalog.EndpointPaths["completions"], catalog.EndpointPaths["embeddings"], catalog.EndpointPaths["responses"]),
	formatAnthropic: catalog.EndpointPaths["messages"],
}

// externalHeaders 是外部来源的响应里可以交给调用方的响应头。别的可能写着我们在对方那里的账号。
var externalHeaders = []string{"Content-Type", "Content-Length", "Content-Encoding", "Cache-Control", "Retry-After"}

// newExternalTransport 新建连外部来源用的连接池，和连副本的分开。只走 https，也不跟随跳转。
// 代理和内部 CA 用全局设置里的，和控制面访问外网一样。
func newExternalTransport(d *net.Dialer, e *pb.GwEgress) *http.Transport {
	proxy := (&httpproxy.Config{HTTPSProxy: e.GetHttpsProxy(), NoProxy: e.GetNoProxy()}).ProxyFunc()
	var pool *x509.CertPool // 空表示只信任公共的
	if e.GetCa() != "" {
		var err error
		if pool, err = x509.SystemCertPool(); err != nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM([]byte(e.Ca))
	}
	return &http.Transport{
		Proxy:               func(r *http.Request) (*url.URL, error) { return proxy(r.URL) },
		DialContext:         d.DialContext,
		TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: dialTimeout,
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     30 * time.Second,
	}
}

// externalDeployments 把外部来源写成部署的样子。
func externalDeployments(es []*pb.GwExternal) []*pb.GwDeployment {
	var out []*pb.GwDeployment
	for _, e := range es {
		name, models := wire.ExternalTarget(e.Name), map[string]string{}
		for _, m := range e.Models {
			models[m] = m
		}
		out = append(out, &pb.GwDeployment{Name: name, Replicas: []*pb.GwReplica{{
			Id: name, State: stateReady, Endpoints: []string{e.BaseUrl}, EngineKeys: []string{e.Key}, Paths: externalPaths[e.Format], AdapterModels: models,
		}}})
	}
	return out
}

// external 返回目标对应的外部来源，是部署时为空。
func (c *config) external(target string) *pb.GwExternal {
	name, ok := wire.External(target)
	if !ok {
		return nil
	}
	return c.externals[name]
}

// barred 判断服务能不能用一个外部来源，不能用时说明原因。这里只看和请求无关的：放行了没有，这个月用完没有。
func (p *Proxy) barred(c *config, e *pb.GwExternal, name, service, project string) *apiError {
	if e == nil {
		return unavailable("no_available_replica", "服务 %s 用的外部来源 %s 已经删除。请让管理员换一个目标", service, name)
	}
	if !slices.Contains(e.Projects, project) {
		return &apiError{status: http.StatusForbidden, typ: "permission_error", code: "external_not_allowed", final: true,
			text: fmt.Sprintf("服务 %s 会把请求发到外部来源 %s，项目 %s 没有放行，所以没有发。需要的话，请管理员在“系统设置 → 外部来源”里放行", service, e.Name, project)}
	}
	if e.Limit == nil {
		return nil
	}
	l := layer{wire.ExternalTarget(e.Name), "外部来源 " + e.Name + " ", "管理员在“系统设置 → 外部来源”里调大", e.Limit}
	if err := p.quotas.check([]layer{l}, amounts{wire.InTokens: 1, wire.InRequests: 1, wire.InCost: 1}, c.fleet); err != nil {
		err.status, err.typ = http.StatusServiceUnavailable, "server_error"
		err.code = "external_limit"
		return err
	}
	return nil
}

// admit 从服务的目标里去掉这个请求不能用的外部来源。原因记在 x.barred 里，都用不了时告诉调用方。
func (x *exchange) admit(s *pb.GwService, ts []*pb.GwTarget) []target {
	var out []target
	for _, t := range ts {
		v := target{deployment: t.Deployment, weight: t.Weight, adapter: t.Adapter}
		if name, ok := wire.External(t.Deployment); ok {
			v.external, v.overload = true, t.OnOverload
			err := x.p.barred(x.cfg, x.cfg.externals[name], name, s.Name, s.Project)
			if err == nil {
				err = x.mayLeave(s, t, x.cfg.externals[name])
				x.special = x.special || err != nil
			}
			if err != nil {
				x.barred = append(x.barred, err)
				continue
			}
		}
		out = append(out, v)
	}
	return out
}

// mayLeave 看和调用方、接口有关的。管理员可以让一把密钥访问别的项目的服务，所以密钥所在的项目也要放行。
func (x *exchange) mayLeave(s *pb.GwService, t *pb.GwTarget, e *pb.GwExternal) *apiError {
	if x.who.key.GetBenchmark() {
		return invalid("压测不会发到外部来源 %s：要花钱，测出来的也不是自己的部署", e.Name)
	}
	if k := x.who.key; k != nil && k.Project != s.Project {
		if err := x.p.barred(x.cfg, e, e.Name, s.Name, k.Project); err != nil {
			return err
		}
	}
	if x.r.Method != http.MethodPost || !slices.Contains(externalPaths[e.Format], x.r.URL.Path) {
		return &apiError{status: http.StatusNotFound, typ: "invalid_request_error", code: "endpoint_not_supported", text: fmt.Sprintf("服务 %s 用的外部来源 %s 不支持接口 %s。请换用支持它的服务", s.Name, e.Name, x.r.URL.Path)}
	}
	if s.Price == nil && e.Prices[t.Adapter] != nil { // 服务自己有单价时，前面已经看过成本额度
		return x.checkQuota(amounts{wire.InCost: 1})
	}
	return nil
}

// usable 列出一个服务分流的目标里现在能用的，用来判断还要不要说“正在用备用目标”。
func (p *Proxy) usable(c *config, s *pb.GwService) []*pb.GwTarget {
	return slices.DeleteFunc(slices.Clone(s.Targets), func(t *pb.GwTarget) bool {
		name, ok := wire.External(t.Deployment)
		return ok && p.barred(c, c.externals[name], name, s.Name, s.Project) != nil
	})
}

// outside 是处理这个请求的外部来源，由部署处理时为空。
func (x *exchange) outside() *pb.GwExternal {
	if x.lease == nil {
		return nil
	}
	return x.cfg.external(x.lease.deployment)
}

// handler 是处理请求的一方，用在错误提示里。
func (x *exchange) handler() string {
	if e := x.outside(); e != nil {
		return "外部来源 " + e.Name
	}
	return "副本"
}

// advice 是处理请求的一方出错时，让调用方找谁。
func (x *exchange) advice() string {
	if x.outside() != nil {
		return "反复出现时请让管理员核对外部来源"
	}
	return "反复出现时请在控制台查看副本日志"
}

// externalRequest 生成发给外部来源的请求。请求头和请求体都是重新写的，调用方带来的只有请求体里和生成有关的部分。
func (x *exchange) externalRequest(ctx context.Context, e *pb.GwExternal, l *lease, pl *payload) (*http.Request, error) {
	u, err := url.Parse(l.addr)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("外部来源的地址不是 https")
	}
	path := x.r.URL.Path
	if e.Format != formatAnthropic || strings.HasSuffix(u.Path, "/v1") { // OpenAI 格式的地址里已经有版本号，不一定是 v1
		path = strings.TrimPrefix(path, "/v1")
	}
	u.Path += path
	body, size := pl.outside(names{model: l.model, previous: x.previous}, x.r.URL.Path == pathResponses)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	req.Header = http.Header{"Content-Type": {"application/json"}, "User-Agent": {"yaihub"}}
	if e.Format == formatAnthropic {
		v := x.r.Header.Get("Anthropic-Version")
		if v == "" {
			v = anthropicVersion
		}
		req.Header.Set("Anthropic-Version", v)
		req.Header.Set("X-Api-Key", l.engineKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+l.engineKey)
	}
	return req, nil
}

// reaction 是收到响应头以后怎么办。
type reaction struct {
	next  bool      // 请求没有被处理，可以换一个目标
	eject bool      // 暂时不再选它
	own   *apiError // 没有别的目标时，用它代替对方的回答
}

// judge 看副本或外部来源的状态码。
func (x *exchange) judge(resp *http.Response) reaction {
	code, e := resp.StatusCode, x.outside()
	switch {
	case code == http.StatusServiceUnavailable:
		return reaction{next: true, eject: true}
	case code == http.StatusBadGateway:
		return reaction{eject: true}
	case e == nil:
		return reaction{}
	case code == statusOverloaded:
		return reaction{next: true, eject: true}
	case code == http.StatusTooManyRequests: // 可能只是限流，下一个请求就好了
		return reaction{next: true}
	}
	why := ""
	switch {
	case code == http.StatusUnauthorized || code == http.StatusPaymentRequired || code == http.StatusForbidden:
		why = "不接受我们的凭据，或账号不能用了"
	case code == http.StatusNotFound:
		why = "没有这个模型或接口"
	case code >= 300 && code < 400:
		why = "要求跳转到别的地址，网关不跟随"
	default:
		return reaction{}
	}
	// 原样转给调用方的话，它会以为是自己的密钥错了。
	return reaction{next: true, eject: code != http.StatusNotFound, own: &apiError{status: http.StatusBadGateway, typ: "server_error", code: codeExternal,
		text: fmt.Sprintf("外部来源 %s 拒绝了请求（%d）：%s。请让管理员核对它的地址、凭据和模型名", e.Name, code, why)}}
}

// withheld 是不发给外部的字段：里面可能是手机号、工号。
var withheld = []string{"user", "safety_identifier", "prompt_cache_key", "metadata"}

func isWithheld(name string) bool {
	return slices.ContainsFunc(withheld, func(s string) bool { return strings.EqualFold(s, name) }) // 有的服务端读字段名不分大小写
}

// noOutside 用在不会发给外部的请求上。
func noOutside(names, bool) (io.Reader, int64) { return http.NoBody, 0 }
