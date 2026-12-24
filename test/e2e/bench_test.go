// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

const guidellm = "ghcr.io/vllm-project/guidellm:0.9.0"

// benchNodes 给两个节点放好压测镜像和 tokenizer。
func benchNodes(t *testing.T) {
	t.Helper()
	tok := os.Getenv("YAIHUB_E2E_TOKENIZER")
	if _, err := docker("image", "inspect", guidellm); err != nil || tok == "" {
		t.Skip("没有 GuideLLM 镜像或 tokenizer 目录")
	}
	for _, n := range []string{"node1", "node2"} {
		box := project + "-" + n + "-1"
		if out, err := docker("cp", tok+"/.", box+":/data/models/demo/"); err != nil {
			t.Fatalf("复制 tokenizer：%v %s", err, out)
		}
		if _, err := trySh(n, "docker image inspect "+guidellm); err == nil {
			continue
		}
		if out, err := exec.Command("sh", "-c", "docker save "+guidellm+" | docker exec -i "+box+" docker load -q").CombinedOutput(); err != nil {
			t.Fatalf("导入镜像：%v %s", err, out)
		}
	}
}

// clean 检查节点上没有留下压测的容器和文件，文件里有临时密钥。
func clean(t *testing.T) {
	t.Helper()
	for _, n := range []string{"node1", "node2"} {
		if x := sh(t, n, "ls /var/lib/yaihub/state | grep bench- || true; docker ps -aq --filter label=yaihub.benchmark"); x != "" {
			t.Errorf("%s 上有残留：%s", n, x)
		}
	}
}

// TestBenchmarkCancel 在真实的压测容器运行时取消：容器很快停掉，不留文件，被测副本恢复。
func TestBenchmarkCancel(t *testing.T) { // 2-D1
	benchNodes(t)
	a := deploy(t, "benchstop", 1, 1, "env: { FAKE_TOKENS: \"32\" }")
	none := 0
	in := api.BenchmarkInput{Deployment: a.name, Mode: api.BenchConcurrency, Levels: []float64{2}, LevelSeconds: 300, WarmupSeconds: &none, Confirm: true}
	var b api.Benchmark
	ok(t, "POST", "/benchmarks", in, &b)
	eventually(t, 3*time.Minute, "压测容器在运行", func() bool {
		x, _ := trySh("node1", "docker ps -q --filter label=yaihub.benchmark")
		y, _ := trySh("node2", "docker ps -q --filter label=yaihub.benchmark")
		return x+y != ""
	})
	start := time.Now()
	ok(t, "POST", "/benchmarks/"+b.Id+"/cancel", nil, &b)
	if b.State != api.BenchCancelled {
		t.Fatalf("取消后是 %s：%s", b.State, b.Message)
	}
	t.Logf("%s 内停下", time.Since(start).Round(10*time.Millisecond))
	time.Sleep(time.Second)
	clean(t)
	eventually(t, 15*time.Second, "副本恢复接收请求", func() bool { return a.chat() == nil })
}

// TestBenchmark 用真实的 GuideLLM 镜像压假引擎：节点代理起容器，流量经过网关，结果由控制面重算。
// 要先 docker pull 上面的镜像，并用 YAIHUB_E2E_TOKENIZER 给出一个装有 tokenizer 文件的目录。
func TestBenchmark(t *testing.T) { // 2-D1、2-D2、2-D3
	benchNodes(t)
	a := deploy(t, "bench", 2, 1, "env: { FAKE_MAX_RUNNING: \"4\", FAKE_KV_USAGE: \"0.5\", FAKE_TOKENS: \"32\" }")
	warm := 10
	run := func(in api.BenchmarkInput) (b api.Benchmark) {
		in.Deployment, in.WarmupSeconds, in.LevelSeconds = a.name, &warm, 20
		ok(t, "POST", "/benchmarks", in, &b)
		total, bad := a.traffic(func() {
			eventually(t, 12*time.Minute, "压测结束", func() bool {
				ok(t, "GET", "/benchmarks/"+b.Id, nil, &b)
				return !b.FinishedAt.IsZero()
			})
		})
		t.Logf("%s：%s；节点 %s；瓶颈 %s；警告 %v；期间线上请求 %d 个，失败 %d 个\n%s", b.State, b.Message, b.Node, b.Bottleneck.Title, b.Warnings, total, bad, b.Command)
		for _, l := range b.Levels {
			t.Logf("%-6s 负载 %-4g %4d 个请求 出错 %d  %.2f 次/秒  输出 %.0f token/秒  TTFT P50/P95 %.0f/%.0f ms  TPOT P95 %.1f ms  达标 %.0f%%  KV %.0f  压测机 CPU %.0f", l.Phase, l.Load, l.Requests, l.Errors, l.RequestRate, l.OutputTokenRate, l.Ttft.P50, l.Ttft.P95, l.Tpot.P95, l.SloShare*100, l.PeakKvUsage, l.ClientCpu)
		}
		if b.State != api.BenchSucceeded || bad > 0 {
			t.Fatal("压测没有成功，或线上请求受了影响")
		}
		return b
	}
	load := api.BenchmarkLoad{InputTokens: 64, OutputTokens: 32}
	slo := []api.SloTarget{{Metric: api.SloTtft, Max: 200}, {Metric: api.SloTpot, Max: 60}}
	b := run(api.BenchmarkInput{Mode: api.BenchAuto, MaxConcurrency: 16, Load: load, Slo: slo})
	if b.Capacity.Concurrency < 2 || b.Capacity.Concurrency > 8 || b.Capacity.LowerBound || b.ProfileId == "" {
		t.Errorf("引擎同时只能处理 4 个请求，安全容量却是 %+v", b.Capacity)
	}
	names := map[string]int{}
	for _, s := range b.Timeline {
		names[s.Name] = max(names[s.Name], len(s.Points))
	}
	t.Logf("时间轴：%v", names)
	for _, n := range []string{"kv_usage", "running", "device_utilization", "client_cpu", "bench_requests", "bench_ttft"} {
		if names[n] < 30 {
			t.Errorf("时间轴缺少 %s", n)
		}
	}
	var c api.DeploymentCapacity
	ok(t, "GET", fmt.Sprintf("/deployments/%s/capacity?target=%.0f", a.name, b.Capacity.TokenRate*3), nil, &c)
	if c.Headroom == nil || c.Advice.Replicas != 4 {
		t.Errorf("余量或建议不对：%+v", c)
	} else {
		t.Logf("余量 %.0f%%；%s", *c.Headroom, c.Advice.Message)
	}
	// 压测期间一直有线上请求，正好作为流量形状。
	b = run(api.BenchmarkInput{Mode: api.BenchRate, Levels: []float64{5}, Load: api.BenchmarkLoad{Kind: api.LoadShape}, Slo: slo})
	if r := b.Levels[0].RequestRate; r < 3.5 || r > 6.5 || !strings.HasPrefix(b.Shape, "线上流量") {
		t.Errorf("请求率 5 实测 %.2f，负载 %s", r, b.Shape)
	}
	clean(t)
}
