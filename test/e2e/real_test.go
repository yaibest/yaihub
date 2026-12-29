// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// makeAdapters 在引擎镜像里造两个 LoRA 适配器：zero 的权重全是 0，loud 的很大。
const makeAdapters = `
import json, os, torch
from safetensors.torch import save_file
c = json.load(open("/models/qwen/config.json"))
heads = c["num_attention_heads"] * c["head_dim"]
torch.manual_seed(0)
for name, scale in (("zero", 0.0), ("loud", 5.0)):
    d = "/models/" + name
    os.makedirs(d, exist_ok=True)
    w = {}
    for i in range(c["num_hidden_layers"]):
        p = f"base_model.model.model.layers.{i}.self_attn.q_proj.lora_"
        w[p + "A.weight"] = torch.randn(8, c["hidden_size"])
        w[p + "B.weight"] = torch.randn(heads, 8) * scale
    save_file(w, d + "/adapter_model.safetensors")
    json.dump({"peft_type": "LORA", "task_type": "CAUSAL_LM", "r": 8, "lora_alpha": 8, "target_modules": ["q_proj"], "bias": "none", "base_model_name_or_path": "Qwen/Qwen3-0.6B"}, open(d + "/adapter_config.json", "w"))
`

// TestReal 换上 CPU 版的真 vLLM，走一遍完整的平台：部署两个副本和两个 LoRA 适配器，用官方 SDK 经网关访问三种接口，最后核对用量。
// 要先下载 Qwen/Qwen3-0.6B，用 YAIHUB_E2E_MODEL 指出目录；见 Makefile 的 real。
func TestReal(t *testing.T) { // 2-F1、2-F3
	model := os.Getenv("YAIHUB_E2E_MODEL")
	if model == "" {
		t.Fatal("用 YAIHUB_E2E_MODEL 指出 Qwen3-0.6B 的目录")
	}
	const name = "real"
	image := "vllm/vllm-openai-cpu:v0.35.0-" + map[string]string{"arm64": "arm64", "amd64": "x86_64"}[runtime.GOARCH]
	shell := func(script string) {
		t.Helper()
		if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%s：%v\n%s", script, err, out)
		}
	}
	node := project + "-node1-1"
	// COPYFILE_DISABLE：不让 macOS 的 tar 夹带 ._ 开头的文件，引擎会把它们当成权重。
	shell("docker image inspect " + image + " >/dev/null 2>&1 || docker pull -q " + image)
	shell("docker exec " + node + " docker image inspect " + image + " >/dev/null 2>&1 || docker save " + image + " | docker exec -i " + node + " docker load -q")
	shell("docker exec " + node + " mkdir -p /data/models/qwen && COPYFILE_DISABLE=1 tar -C '" + model + "' -chf - . | docker exec -i " + node + " tar -C /data/models/qwen -xf -")
	shell("docker exec -i " + node + " docker run --rm -i -v /data/models:/models --entrypoint python3 " + image + " - <<'PY'\n" + makeAdapters + "PY")

	// 除了镜像、卡的种类和 CPU 要用的一个环境变量，其余和内置的 vLLM 一字不差。
	b, err := os.ReadFile("../../catalog/engines/vllm-v0.35.0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	before, rest, _ := strings.Cut(string(b), "requires:\n")
	_, after, _ := strings.Cut(rest, "\nargs:\n")
	y := strings.NewReplacer("name: v0.35.0\n", "name: cpu\n", "image: vllm/vllm-openai:v0.35.0", "image: "+image, "devices: [nvidia]", "devices: [fake]",
		"\nenv:\n", "\nenv:\n  VLLM_CPU_KVCACHE_SPACE: \"1\"\n").Replace(before + "args:\n" + after)
	ok(t, "POST", "/engines/vllm/versions", api.EngineVersionInput{Yaml: y}, nil)
	ok(t, "POST", "/nodes/node2/actions", api.NodeAction{Action: "cordon"}, nil) // 镜像只装进了 node1
	defer ok(t, "POST", "/nodes/node2/actions", api.NodeAction{Action: "uncordon"}, nil)

	a := &app{t: t, name: name}
	t.Cleanup(a.remove)
	t.Cleanup(func() {
		for _, s := range []string{"-zero", "-loud"} {
			_, _, _ = call("DELETE", "/services/"+name+s, nil)
		}
	})
	yaml := fmt.Sprintf(`kind: Deployment
name: %[1]s
model: { source: local, id: /data/models/qwen }
engine: vllm
engineVersion: cpu
replicas: 2
resources: { layout: { tp: 1 } }
args: [--enforce-eager, --max-model-len=4096, --enable-auto-tool-choice, --tool-call-parser=hermes, --reasoning-parser=qwen3]
env: { VLLM_ENABLE_RESPONSES_API_STORE: "1" }
adapters:
  - { name: zero, model: { source: local, id: /data/models/zero } }
  - { name: loud, model: { source: local, id: /data/models/loud } }
---
kind: Service
name: %[1]s
targets: [{ deployment: %[1]s, weight: 100 }]
---
kind: Service
name: %[1]s-zero
targets: [{ deployment: %[1]s, weight: 100, adapter: zero }]
---
kind: Service
name: %[1]s-loud
targets: [{ deployment: %[1]s, weight: 100, adapter: loud }]
`, name)
	since := time.Now()
	ok(t, "POST", "/apply", api.ApplyInput{Yaml: yaml}, nil)
	var k api.ApiKeyCreated
	ok(t, "POST", "/api-keys", api.ApiKeyInput{Name: fmt.Sprintf("%s-%d", name, time.Now().UnixNano())}, &k)
	a.key = k.Key
	a.running(8 * time.Minute)
	t.Logf("两个副本 %s 后就绪", time.Since(since).Round(time.Second))
	time.Sleep(3 * time.Second) // 网关收到新密钥

	c := exec.Command("uv", "run", "--no-project", "--script", "../compat/clients/real_engine.py")
	c.Env = append(os.Environ(), "YAIHUB_URL="+gateway, "YAIHUB_KEY="+a.key, "YAIHUB_MODEL="+name)
	out, err := c.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var want map[string][3]int64
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &want); err != nil || len(want) != 3 {
		t.Fatalf("最后一行不是用量：%v %v", err, want)
	}
	generated := int64(0)
	for s, w := range want {
		generated += w[2]
		var got api.UsageRow
		eventually(t, 15*time.Second, s+" 的用量和引擎报的一致", func() bool {
			var rows []api.UsageRow
			ok(t, "GET", "/usage?key="+k.ApiKey.Id+"&service="+s+"&groupBy=service&step=total&since="+url.QueryEscape(since.Add(-time.Hour).UTC().Format(time.RFC3339)), nil, &rows)
			if len(rows) > 0 {
				got = rows[0]
			}
			return got.InputTokens == w[1] && got.OutputTokens == w[2]
		})
		t.Logf("%s：引擎报的 %v，平台记的 %d 个请求、%d、%d", s, w, got.Requests, got.InputTokens, got.OutputTokens)
	}
	// 1A-J3：从真引擎的指标换算出来的数，和它在回答里报的对得上。
	var stats []api.EngineStats
	eventually(t, 30*time.Second, "引擎指标里的已生成 token 数和回答里报的一致", func() bool {
		sum := 0.0
		stats = nil
		for _, r := range a.replicas() {
			x := r.Members[0].Metrics
			stats, sum = append(stats, x), sum+x.GeneratedTokens
		}
		return int64(sum) >= generated && int64(sum) <= generated+100 // 等待就绪时还试过几个请求
	})
	ttft := 0.0 // 只看最近一分钟，机器慢时另一个副本可能那么久没有接到请求
	for _, x := range stats {
		ttft = max(ttft, x.TtftP95)
		if x.KvUsage == nil || x.Running == nil || x.Waiting == nil || x.MemoryBytes < 500<<20 {
			b, _ := json.Marshal(x)
			t.Errorf("缺少引擎指标：%s", b)
		}
	}
	if ttft <= 0 {
		t.Error("引擎指标里没有首 token 延迟")
	}
	b, _ = json.Marshal(stats)
	t.Logf("引擎指标：%s", b)
}
