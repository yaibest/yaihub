// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strconv"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
)

const (
	logBatch      = 100
	logFlush      = 200 * time.Millisecond
	logTailMax    = 5000
	logWaitCreate = time.Second
)

// streamLog 把一个成员的日志转发给控制面。跟随模式下，容器重建后自动接上新的容器。
func (s *session) streamLog(ctx context.Context, r *pb.LogRequest) {
	k := memberKey{r.ReplicaId, r.Rank}
	var mu sync.Mutex
	var buf [][]byte
	flush := func() {
		mu.Lock()
		b := buf
		buf = nil
		mu.Unlock()
		if len(b) > 0 {
			s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Log{Log: &pb.LogChunk{StreamId: r.StreamId, LinesJson: b}}})
		}
	}
	tctx, stop := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(logFlush)
		defer t.Stop()
		for {
			select {
			case <-tctx.Done():
				return
			case <-t.C:
				flush()
			}
		}
	}()
	tail := strconv.Itoa(min(max(int(r.Tail), 1), logTailMax))
	last, msg := "", ""
	for ctx.Err() == nil {
		id := s.a.containerOf(ctx, k)
		if id == "" || id == last {
			if !r.Follow {
				if id == "" {
					msg = "这个成员现在没有容器；启动失败时的日志在诊断里"
				}
				break
			}
			if !s.a.manages(k) {
				msg = "副本已停止"
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(logWaitCreate):
			}
			continue
		}
		if last != "" {
			tail = "all" // 重建后的容器从头显示
		}
		last = id
		if err := s.a.dk.logs(ctx, id, tail, r.Follow, func(l logLine) bool {
			b := toJSON(api.LogLine{Replica: r.ReplicaId, Member: int(r.Rank), Stderr: l.stderr, Text: s.a.redact(l.text), Time: l.time})
			mu.Lock()
			buf = append(buf, b)
			full := len(buf) >= logBatch
			mu.Unlock()
			if full {
				flush()
			}
			return ctx.Err() == nil
		}); err != nil && !r.Follow {
			msg = "读取日志失败：" + err.Error()
			break
		}
		if !r.Follow {
			break
		}
	}
	stop()
	if ctx.Err() == nil {
		flush()
		s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Log{Log: &pb.LogChunk{StreamId: r.StreamId, Eof: true, Error: msg}}})
	}
}

func (a *Agent) manages(k memberKey) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.members[k] != nil
}

func (a *Agent) containerOf(ctx context.Context, k memberKey) string {
	cs, err := a.dk.owned(ctx, "member")
	if err != nil {
		return ""
	}
	id, at := "", int64(-1)
	for _, c := range cs {
		if labelKey(c.Labels) == k && c.Created > at {
			id, at = c.ID, c.Created
		}
	}
	return id
}
