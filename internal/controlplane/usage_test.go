// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

// 几个网关同时上报同一批密钥的用量，写库不能互相死锁，一条都不能少。
func TestUsageFromManyGateways(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	const gateways, batches, keys = 4, 25, 120
	at := time.Now().UnixMilli()
	var wg sync.WaitGroup
	for g := range gateways {
		wg.Go(func() {
			for n := range batches {
				in := &pb.UsageBatch{BatchId: fmt.Sprintf("g%d-%d", g, n)}
				for _, k := range rand.Perm(keys) {
					in.Records = append(in.Records, &pb.RequestRecord{UnixMs: at, KeyId: fmt.Sprintf("k%d", k), Service: "svc", InputTokens: 1, Status: 200, LatencyMs: 1, Voice: fmt.Sprintf("v%d", k)})
				}
				if _, err := c.s.saveUsage(t.Context(), "gw", in); err != nil {
					t.Errorf("网关 %d 的第 %d 批：%v", g, n, err)
				}
			}
		})
	}
	wg.Wait()
	var requests, tokens int64
	if err := c.s.db.QueryRow(t.Context(), `SELECT sum(requests), sum(input_tokens) FROM usage_minutes`).Scan(&requests, &tokens); err != nil {
		t.Fatal(err)
	}
	if want := int64(gateways * batches * keys); requests != want || tokens != want {
		t.Errorf("应有 %d 个请求，记下 %d 个、%d token", want, requests, tokens)
	}
}

// 只有非流式请求的分钟没有首 token 延迟，图上不能画成 0。
func TestTrafficWithoutStreams(t *testing.T) {
	m := newMetricStore()
	now := time.Now().Truncate(time.Minute)
	m.record(&pb.RequestRecord{UnixMs: now.Add(-2 * time.Minute).UnixMilli(), Service: "svc", Status: 200, LatencyMs: 900})
	m.record(&pb.RequestRecord{UnixMs: now.Add(-time.Minute).UnixMilli(), Service: "svc", Status: 200, LatencyMs: 900, TtftMs: 80, Stream: true})
	reqs, p50, p95, errs := m.trafficSeries("service/svc", 60)
	if len(reqs) != 60 || len(errs) != 60 || len(p50) != 1 || len(p95) != 1 || p95[0][1] <= 0 {
		t.Errorf("请求 %d 个点，错误 %d 个点，首字延迟 %v %v", len(reqs), len(errs), p50, p95)
	}
}
