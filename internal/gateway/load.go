// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

const (
	metricsEvery   = time.Second
	metricsTimeout = 900 * time.Millisecond
	maxMetricsBody = 16 << 20
)

var errNoMetrics = errors.New("引擎没有给出排队数和运行数")

// watchLoad 每秒读一次引擎指标。只读需要按负载选择的副本。
func (p *Proxy) watchLoad(ctx context.Context) {
	t := time.NewTicker(metricsEvery)
	defer t.Stop()
	for {
		p.sampleLoad(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (p *Proxy) sampleLoad(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, metricsTimeout)
	defer cancel()
	type job struct {
		id              string
		endpoints, keys []string
		m               *pb.GwMetrics
	}
	var jobs []job
	wanted := p.cfg.Load().byLoad
	p.bal.mu.Lock()
	for dep := range wanted {
		for _, r := range p.bal.byDep[dep] {
			if r.metrics != nil && !r.draining {
				jobs = append(jobs, job{r.id, r.endpoints, r.engineKeys, r.metrics})
			}
		}
	}
	p.bal.mu.Unlock()
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Go(func() {
			waiting, running := 0.0, 0.0
			for i, addr := range j.endpoints {
				w, r, err := p.readMetrics(ctx, addr, j.keys[i], j.m)
				if err != nil {
					return // 保留旧值，过期后自动退回最少在途请求
				}
				waiting, running = waiting+w, running+r
			}
			p.bal.mu.Lock()
			defer p.bal.mu.Unlock()
			if r := p.bal.replicas[j.id]; r != nil {
				r.waiting, r.running, r.sampled = waiting, running, p.bal.now()
			}
		})
	}
	wg.Wait()
}

func (p *Proxy) readMetrics(ctx context.Context, addr, key string, m *pb.GwMetrics) (waiting, running float64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+m.Path, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := p.transport.RoundTrip(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	s := bufio.NewScanner(io.LimitReader(resp.Body, maxMetricsBody))
	s.Buffer(nil, 1<<20)
	found := false
	for s.Scan() {
		if v, ok := sample(s.Text(), m.Waiting); ok {
			waiting, found = waiting+v, true
		} else if v, ok := sample(s.Text(), m.Running); ok {
			running, found = running+v, true
		}
	}
	if err := s.Err(); err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, errNoMetrics
	}
	return waiting, running, nil
}

// sample 从 Prometheus 文本的一行里取出指定指标的值。
func sample(line, name string) (float64, bool) {
	rest, ok := strings.CutPrefix(line, name)
	if name == "" || !ok || rest == "" || (rest[0] != '{' && rest[0] != ' ') {
		return 0, false
	}
	if i := strings.LastIndexByte(rest, '}'); i >= 0 {
		rest = rest[i+1:]
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return v, err == nil && v >= 0
}
