// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/simnode"
)

func TestBenchRequest(t *testing.T) {
	build := func(args ...string) (api.BenchmarkInput, error) {
		var x benchFlags
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		x.register(fs)
		pos, err := parse(fs, args, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		return x.request(pos)
	}
	in, err := build("demo", "--mode=concurrency", "--levels=1,2,4", "--slo", "ttft=500,tpot=40", "--input=512", "--output=64")
	if err != nil || in.Deployment != "demo" || len(in.Levels) != 3 || len(in.Slo) != 2 || in.Slo[1] != (api.SloTarget{Metric: api.SloTpot, Max: 40}) || in.Load.InputTokens != 512 || *in.WarmupSeconds != 30 {
		t.Fatalf("得到 %+v %v", in, err)
	}
	if in, err = build("--service=qwen", "--shape", "--hours=48"); err != nil || in.Service != "qwen" || in.Load.Kind != api.LoadShape || in.Load.Hours != 48 || in.Mode != api.BenchAuto {
		t.Fatalf("得到 %+v %v", in, err)
	}
	for _, bad := range [][]string{{}, {"demo", "--service=x"}, {"demo", "--levels=a"}, {"demo", "--slo=ttft"}} {
		if _, err := build(bad...); err == nil {
			t.Errorf("%v 应该报错", bad)
		}
	}
}

// TestBenchCommands 对真实的控制面和网关执行压测命令；压测工具由模拟节点代替，直接返回固定的结果。
func TestBenchCommands(t *testing.T) {
	db, dir, addr := testdb.URL(t), t.TempDir(), freePort(t)
	t.Setenv("YAIHUB_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	gw := freePort(t)
	t.Setenv("YAIHUB_GATEWAY_URL", "http://"+gw)
	defer start(t, addr, db, dir)()
	pass := regexp.MustCompile(`临时密码：(\S+)`).FindStringSubmatch(must(t, "", "reset-password", "--database", db))[1]
	eventually(t, func() bool {
		_, err := cli(t, "y\n"+pass+"\nnew-password-1\nnew-password-1\n", "login", "https://"+addr)
		return err == nil
	}, "登录")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- gateway.Run(ctx, gateway.Config{ID: "gw-1", AccessLog: io.Discard, Listen: gw, Server: "https://" + addr, CAFile: filepath.Join(dir, "gateway", "ca.crt"), TokenFile: filepath.Join(dir, "gateway", "token"), DataDir: t.TempDir(), OnListen: func(net.Addr) {}})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	var hang atomic.Bool
	tool := func(typ string, raw []byte) (any, error) {
		var a bench.Args
		_ = json.Unmarshal(raw, &a)
		if typ != bench.Cmd || a.Prepare {
			return nil, nil
		}
		if hang.Load() {
			time.Sleep(3 * time.Second)
		}
		r := bench.Result{Seconds: 5, Command: "docker run 模拟"}
		for i := range 50 {
			r.Records = append(r.Records, bench.Record{Start: float64(time.Now().Unix()-5) + float64(i)/10, TTFT: .1, Latency: .5, In: 1024, Out: 11})
		}
		return r, nil
	}
	join := must(t, "", "node", "add")
	n, err := simnode.Join(context.Background(), simnode.Config{Server: addr, Fingerprint: regexp.MustCompile(`--ca-sha256 (\S+)`).FindStringSubmatch(join)[1], Token: regexp.MustCompile(`--token (\S+)`).FindStringSubmatch(join)[1], Name: "gpu-01", Devices: 2, Command: tool})
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	defer n.Kill()
	engine, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "a.yaml")
	if err := os.WriteFile(f, []byte(strings.Replace(string(engine), "ghcr.io/yaibest/yaihub-fake-engine:dev", "127.0.0.1:1/fake:v1", 1)+"\n---\nkind: Deployment\nname: demo\nmodel: { source: local, id: /data/demo }\nengine: fake\nengineVersion: v1\nreplicas: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, "", "apply", "-f", f, "--yes")
	eventually(t, func() bool { return strings.Contains(must(t, "", "deploy", "ls"), "1/1") }, "部署就绪")
	if out := must(t, "", "capacity", "demo"); !strings.Contains(out, "还没有容量档案") {
		t.Errorf("没有档案时应说明：%s", out)
	}
	// 只有一个副本：不确认就不压。
	if _, err := cli(t, "n\n", "bench", "run", "demo"); err == nil {
		t.Fatal("没有确认就开始了")
	}
	out := must(t, "y\n", "bench", "run", "demo", "--mode=concurrency", "--levels=1,2", "--seconds=5", "--warmup=0")
	for _, want := range []string{"← 安全容量", "100 / 100 ms", "瓶颈：", "同一台节点", "GuideLLM"} {
		if !strings.Contains(out, want) {
			t.Errorf("结果里没有 %q：\n%s", want, out)
		}
	}
	id := strings.Fields(strings.Split(must(t, "", "bench", "ls", "demo"), "\n")[1])[0]
	if out := must(t, "", "bench", "show", id); !strings.Contains(out, "安全容量") {
		t.Errorf("查看结果：%s", out)
	}
	if out := must(t, "", "capacity", "demo", "--target=30000"); !strings.Contains(out, "需要 4 个副本") || !strings.Contains(out, "有效") {
		t.Errorf("容量：%s", out)
	}

	// 自动调优：先看计划，确认后用空着的那张卡依次试；模拟的工具每次结果相同，所以不推荐换。
	if _, err := cli(t, "n\n", "tune", "run", "demo"); err == nil {
		t.Fatal("没有确认就开始调优了")
	}
	if _, err := cli(t, "", "tune", "run", "demo", "--yes", "--try=warp=9"); err == nil {
		t.Fatal("引擎没有的参数应该报错")
	}
	if out := must(t, "y\n", "tune", "run", "demo", "--seconds=5", "--max-concurrency=2", "--try=max_concurrency=8"); !strings.Contains(out, "最大并发请求 8") || !strings.Contains(out, "← 推荐") {
		t.Errorf("调优结果：%s", out)
	}
	tid := strings.Fields(strings.Split(must(t, "", "tune", "ls", "demo"), "\n")[1])[0]
	if out := must(t, "", "tune", "show", tid); !strings.Contains(out, "现在的配置") {
		t.Errorf("查看调优：%s", out)
	}
	hang.Store(true)
	third := strings.TrimSpace(must(t, "", "tune", "run", "demo", "--yes", "--detach"))
	must(t, "", "tune", "cancel", third)
	if out := must(t, "", "tune", "ls"); !strings.Contains(out, "已取消") {
		t.Errorf("取消调优后：%s", out)
	}
	second := strings.TrimSpace(must(t, "", "bench", "run", "demo", "--yes", "--detach", "--warmup=0"))
	must(t, "", "bench", "cancel", second)
	if out := must(t, "", "bench", "ls"); !strings.Contains(out, "已取消") {
		t.Errorf("取消后：%s", out)
	}
	must(t, "", "bench", "rm", id)
	if out := must(t, "", "bench", "ls"); strings.Contains(out, id) {
		t.Errorf("没有删掉：%s", out)
	}
	if out := must(t, "", "tune", "apply", tid, "--number=2", "--yes"); !strings.Contains(out, "修订 2") {
		t.Errorf("用上一组：%s", out)
	}
	must(t, "", "tune", "rm", tid)
	if out := must(t, "", "tune", "ls"); strings.Contains(out, tid) {
		t.Errorf("没有删掉调优：%s", out)
	}
}
