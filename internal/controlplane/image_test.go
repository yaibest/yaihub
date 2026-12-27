// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// 图片生成从搜索到用量走一遍（2-I4）。
func TestImageGeneration(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	hub := newFakeSearch(t)
	c.fakeEngine()
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Env.Huggingface.Endpoint, g.Env.Modelscope.Endpoint = hub.URL, hub.URL
	a.ok("PUT", "/settings", g, nil)
	// 假节点上的卡不是 NVIDIA 的，把内置的那份改成假卡能用。
	y, err := os.ReadFile("../../catalog/engines/vllm-omni-image-v0.34.0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	a.ok("POST", "/engines/vllm-omni-image/versions", api.EngineVersionInput{Yaml: strings.NewReplacer("devices: [nvidia]", "devices: [fake]", "name: v0.34.0", "name: test").Replace(string(y))}, nil)
	c.node(simnode.Config{Name: "gpu-01", Devices: 2, Engines: true})
	eventually(t, 20*time.Second, "上报加速卡", func() bool {
		var v api.Node
		a.ok("GET", "/nodes/gpu-01", nil, &v)
		return v.State == api.NodeOnline && len(v.Devices) == 2
	})

	// 搜索：没有 diffusers 标签的只提示。
	var p api.HubPage
	a.ok("GET", "/hub/models?type=image", nil, &p)
	if len(p.Items) != 2 || p.Items[0].Type != "image" || p.Items[0].Notice != "" || p.Items[0].Recipe != "FLUX.2-klein" || p.Items[1].Notice != notPipeline {
		t.Fatalf("搜索结果不对：%+v", p)
	}
	// 推荐：用图片引擎、独占一张卡，单文件版不计入大小，带上配方里的步数。
	ref := api.ModelRef{Source: api.SourceHuggingFace, Id: p.Items[0].Id}
	var r api.Recommendation
	a.ok("POST", "/deployments/recommend", api.RecommendInput{Model: ref}, &r)
	if r.Model.Type != "image" || r.Model.SizeBytes != 16*gb || r.Model.DenoiserBytes != 8*gb || r.Model.Architecture != "Flux2KleinPipeline" || r.Engine != "vllm-omni-image" || len(r.Options) != 1 {
		t.Fatalf("推荐不对：%+v", r)
	}
	if in := r.Options[0].Input; in.Spec.Resources.MemoryBudget != "" || !strings.Contains(strings.Join(in.Spec.Args, " "), `"num_inference_steps":4`) {
		t.Errorf("推荐的配置不对：%+v", in)
	}

	// 部署到假引擎，经网关生成。
	spec := localSpec()
	spec.Model = ref
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "draw", Replicas: ptr(1), Spec: spec}, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "draw", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "draw", Weight: 100}}}}, nil)
	c.waitState("draw", api.DepRunning)
	if d := c.deployment("draw"); d.Kind != "image" {
		t.Fatalf("部署的类型是 %q", d.Kind)
	}
	a.ok("POST", "/projects", api.ProjectInput{Name: "team-a", Limits: api.Limits{Ipm: 60}}, nil)
	var pr api.Project
	if a.ok("GET", "/projects/team-a", nil, &pr); pr.Limits.Ipm != 60 {
		t.Errorf("项目的限额没有存下来：%+v", pr.Limits)
	}
	a.fails(http.StatusBadRequest, "POST", "/projects", api.ProjectInput{Name: "bad", Limits: api.Limits{Ipm: -1}})
	key := c.key(api.ApiKeyInput{Name: "app", Ipm: 5})
	var keys []api.ApiKey
	if a.ok("GET", "/api-keys", nil, &keys); len(keys) != 1 || keys[0].Ipm != 5 {
		t.Errorf("密钥的限额没有存下来：%+v", keys)
	}
	gw := c.gatewayAt("gw-a", c.addr)
	draw := func(n string) (int, string) {
		req, _ := http.NewRequestWithContext(context.Background(), "POST", "http://"+gw+"/v1/images/generations", strings.NewReader(`{"model":"draw","prompt":"fox","n":`+n+`}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	roomInMinute(20 * time.Second)
	eventually(t, 10*time.Second, "能生成图片", func() bool {
		code, body := draw("3")
		return code == 200 && strings.Count(body, "b64_json") == 3
	})
	if code, body := draw("3"); code != http.StatusTooManyRequests || !strings.Contains(body, "图片") {
		t.Errorf("超过每分钟图片张数时：%d %s", code, body)
	}
	if code, _ := draw("2"); code != 200 {
		t.Errorf("被拒绝的请求占了名额：%d", code)
	}

	// 用量：只计成功的。
	eventually(t, 10*time.Second, "用量入库", func() bool {
		var us []api.UsageRow
		a.ok("GET", "/usage?service=draw", nil, &us)
		var n int64
		for _, u := range us {
			n += u.Images
		}
		return n == 5
	})
	_, csv := a.do("GET", "/usage?format=csv&service=draw", nil)
	if head, _, _ := bytes.Cut(csv, []byte("\n")); !bytes.Contains(head, []byte("图片张数")) {
		t.Errorf("导出里没有图片张数：%s", csv)
	}

	// 压测和自动调优先不支持，说明原因。
	in := autoInput("draw")
	in.Confirm = true
	if s := a.fails(http.StatusBadRequest, "POST", "/benchmarks", in); !strings.Contains(s, "图片生成") {
		t.Errorf("压测的提示不对：%s", s)
	}
	if s := a.fails(http.StatusBadRequest, "POST", "/tunings", api.TuningInput{Deployment: "draw", DryRun: true}); !strings.Contains(s, "图片生成") {
		t.Errorf("调优的提示不对：%s", s)
	}
}
