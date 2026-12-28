// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
)

// accessQueue 是最多攒多少行。标准输出写不过来时，多出来的只计数，不让请求等着。
const accessQueue = 8192

// accessLine 是访问日志的一行，内容和管理接口里的请求记录一样。
type accessLine struct {
	Log string `json:"log"` // 固定是 access，和网关自己的日志区分开
	api.RequestLog
}

// accessLog 把全部请求写到标准输出，由另一个协程写。
type accessLog struct {
	gateway string
	out     io.Writer
	lines   chan []byte
	lost    atomic.Int64
	dropped prometheus.Counter
}

func newAccessLog(gateway string, out io.Writer) *accessLog {
	return &accessLog{gateway: gateway, out: out, lines: make(chan []byte, accessQueue),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{Name: "yaihub_gateway_access_log_dropped_total", Help: "标准输出写不过来，没有写的访问日志行数"})}
}

func (a *accessLog) add(x *exchange, r *pb.RequestLog) {
	v := accessLine{"access", api.RequestLog{
		Time: x.start.UTC(), Id: r.Id, Key: r.KeyId, Service: r.Service, Model: r.Model, Endpoint: r.Endpoint, Gateway: a.gateway, Deployment: r.Deployment, Replica: int(r.ReplicaIndex), ReplicaId: r.ReplicaId,
		Attempts: int(r.Attempts), Status: int(r.Status), Code: r.Code, Stage: api.RequestStage(r.Stage), Stages: r.Stages, Stream: r.Stream, TtftMs: r.TtftMs, LatencyMs: r.LatencyMs, InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
	}}
	if x.who != nil {
		v.Project, v.User = x.owner()
		v.KeyName = x.who.key.GetName()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return // 都是普通的字段，不会发生
	}
	select {
	case a.lines <- append(b, '\n'):
	default:
		a.lost.Add(1)
		a.dropped.Inc()
	}
}

// run 一直写到 ctx 结束，再把攒着的写完。
func (a *accessLog) run(ctx context.Context) {
	w := bufio.NewWriterSize(a.out, 64<<10)
	write := func(b []byte) {
		_, _ = w.Write(b)
		if len(a.lines) > 0 {
			return
		}
		if err := w.Flush(); err != nil {
			w.Reset(a.out) // 出过错的 Writer 不会再写，换一个接着试
		}
		if n := a.lost.Swap(0); n > 0 {
			slog.Warn("访问日志写不过来，少了一部分；请检查收集标准输出的程序", "lost", n)
		}
	}
	for {
		select {
		case b := <-a.lines:
			write(b)
		case <-ctx.Done():
			for {
				select {
				case b := <-a.lines:
					write(b)
				case <-time.After(10 * time.Millisecond):
					return
				}
			}
		}
	}
}
