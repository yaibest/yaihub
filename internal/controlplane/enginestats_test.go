// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
)

// 引擎没有的指标不能显示成 0。
func TestEngineStatsMissing(t *testing.T) { // 2-I3
	m := newMetricStore()
	m.members[memberKey("r", 0)] = &sample{at: time.Now(), values: map[string]float64{catalog.MetricRunning: 0}}
	s := m.engineStats("r", 0)
	if s.Running == nil || *s.Running != 0 || s.Waiting != nil || s.KvUsage != nil {
		t.Errorf("%+v", s)
	}
}

// 引擎版本可以不写 metrics，也可以一个都不映射；网关这时按在途请求数选副本。
func TestGatewayMetricsOptional(t *testing.T) { // 2-I3
	for name, c := range map[string]struct {
		m    *api.EngineMetrics
		want bool
	}{
		"没写":    {nil, false},
		"没有映射":  {&api.EngineMetrics{Path: "/metrics"}, false},
		"映射了排队": {&api.EngineMetrics{Path: "/metrics", Map: map[string]string{catalog.MetricWaiting: "w"}}, true},
	} {
		x := &pb.GwReplica{}
		if err := gatewayFeatures(x, "d", &Revision{Engine: api.EngineVersionSpec{Metrics: c.m}}, &Replica{}); err != nil {
			t.Fatal(err)
		}
		if (x.Metrics != nil) != c.want {
			t.Errorf("%s：%v", name, x.Metrics)
		}
	}
}
