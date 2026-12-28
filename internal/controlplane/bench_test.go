// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
	"github.com/yaibest/yaihub/test/simnode"
)

// loadTool 代替压测容器：看懂同样的命令参数，把真实的请求发到网关。时长缩短到十分之一。
type loadTool struct {
	mu    sync.Mutex
	loads []float64
	seeds map[string]bool
	stop  chan struct{}
	cut   int      // 收到停止指令的次数
	keys  []string // 用过的临时密钥
}

var (
	argStreams = regexp.MustCompile(`"(?:streams|rate)":([\d.]+)`)
	argSeconds = regexp.MustCompile(`seconds=(\d+)`)
)

func newLoadTool() *loadTool { return &loadTool{seeds: map[string]bool{}, stop: make(chan struct{})} }

func (l *loadTool) command(typ string, raw []byte) (any, error) {
	switch typ {
	case bench.CmdStop:
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.cut++; l.cut == 1 {
			close(l.stop)
		}
		return nil, nil
	case bench.Cmd:
	default:
		return nil, nil
	}
	var a bench.Args
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	if a.Prepare {
		return nil, nil
	}
	args := strings.Join(a.Job.Args, " ")
	var be struct{ Target, Model string }
	if err := json.Unmarshal([]byte(a.Job.Args[slices.Index(a.Job.Args, "--backend")+1]), &be); err != nil {
		return nil, err
	}
	load, _ := strconv.ParseFloat(argStreams.FindStringSubmatch(args)[1], 64)
	secs, _ := strconv.ParseFloat(argSeconds.FindStringSubmatch(args)[1], 64)
	l.mu.Lock()
	l.loads = append(l.loads, load)
	l.seeds[a.Job.Args[slices.Index(a.Job.Args, "--seed")+1]] = true
	l.keys = append(l.keys, string(a.Job.Files["key"]))
	l.mu.Unlock()
	begin := time.Now()
	end := begin.Add(time.Duration(secs * float64(time.Second) / 10))
	var mu sync.Mutex
	var out []bench.Record
	var wg sync.WaitGroup
	send := func() {
		r := oneRequest(be.Target, be.Model, string(a.Job.Files["key"]))
		mu.Lock()
		out = append(out, r)
		mu.Unlock()
	}
	stopped := func() bool {
		select {
		case <-l.stop:
			return true
		default:
			return false
		}
	}
	if strings.Contains(args, `"poisson"`) {
		for time.Now().Before(end) && !stopped() {
			wg.Go(send)
			time.Sleep(time.Duration(float64(time.Second) / load))
		}
	} else {
		for range int(load) {
			wg.Go(func() {
				for time.Now().Before(end) && !stopped() {
					send()
				}
			})
		}
	}
	wg.Wait()
	if stopped() {
		return nil, errors.New("压测已取消")
	}
	return bench.Result{Seconds: time.Since(begin).Seconds(), Records: out, Command: "docker run 模拟"}, nil
}

func oneRequest(target, model, key string) bench.Record {
	t := time.Now()
	r := bench.Record{Start: float64(t.UnixMicro()) / 1e6, In: 100}
	req, _ := http.NewRequest("POST", target+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		r.Error = resp.Status
		return r
	}
	for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
		if strings.Contains(sc.Text(), `"content":"`) && !strings.Contains(sc.Text(), `"content":""`) {
			if r.Out++; r.Out == 1 {
				r.TTFT = time.Since(t).Seconds()
			}
		}
	}
	r.Latency = time.Since(t).Seconds()
	return r
}

// benchCluster 有两台节点：gpu-01 放两个副本，gpu-02 空着，用来运行压测工具。
func benchCluster(t *testing.T, replicas int) (*cluster, *loadTool) {
	c := newCluster(t, nil)
	c.fakeEngine()
	c.startGateway()
	tool := newLoadTool()
	slow := func(e *engine.Config) {
		// 一个请求约 0.2 秒：太短的话，机器慢时网关的开销占比大，拐点会测偏。
		e.TTFT, e.TokenInterval, e.MaxRunning = 90*time.Millisecond, 15*time.Millisecond, 4
	}
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true, Metrics: true, Engine: slow, Command: tool.command})
	c.deploy("demo", replicas)
	c.waitState("demo", api.DepRunning)
	c.node(simnode.Config{Name: "gpu-02", Devices: 4, Engines: true, Metrics: true, Engine: slow, Command: tool.command})
	c.admin.ok("POST", "/services", api.ServiceInput{Name: "qwen", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 100}}}}, nil)
	eventually(t, 5*time.Second, "两台节点在线", func() bool {
		var ns []api.Node
		c.admin.ok("GET", "/nodes", nil, &ns)
		return len(ns) == 2 && ns[0].State == api.NodeOnline && ns[1].State == api.NodeOnline
	})
	return c, tool
}

// 压测镜像有好几 GB：优先用已有镜像的节点，不往磁盘快满的节点上拉。
func TestBenchmarkNode(t *testing.T) {
	t.Parallel()
	tools, err := bench.Tools(catalog.Builtin())
	if err != nil {
		t.Fatal(err)
	}
	image := tools[0].Image
	for name, x := range map[string]struct {
		free int64
		have bool
		want string
	}{
		"磁盘快满就不用": {100 << 30, false, "gpu-01"},
		"已有镜像照样用": {100 << 30, true, "gpu-02"},
		"磁盘够就用":   {900 << 30, false, "gpu-02"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, nil)
			tool := newLoadTool()
			var have []api.ImageEntry
			if x.have {
				full, err := launch.Normalize(image)
				if err != nil {
					t.Fatal(err)
				}
				have = []api.ImageEntry{{Ref: full}}
			}
			c.node(simnode.Config{Name: "gpu-01", Devices: 1, Command: tool.command})
			c.node(simnode.Config{Name: "gpu-02", Devices: 1, Command: tool.command, Disk: 1 << 40, DiskFree: x.free, Images: have})
			var w *World
			eventually(t, 5*time.Second, "两台节点在线，盘点已上报", func() bool {
				var err error
				if w, err = c.s.loadWorld(t.Context(), c.s.db); err != nil {
					t.Fatal(err)
				}
				for _, n := range w.Nodes {
					if n.State != api.NodeOnline || n.Inventory.Disk.TotalBytes == 0 {
						return false
					}
				}
				return len(w.Nodes) == 2
			})
			under := &Replica{Members: []*Member{{Node: "gpu-01"}}}
			got, _, err := c.s.prepareBench(t.Context(), w, &benchRun{id: "x", doc: api.Benchmark{Id: "x"}}, &bench.Tool{Image: image}, nil, []*Replica{under}, []string{"http://gw"})
			if err != nil || got != x.want {
				t.Errorf("用了 %q，应为 %q：%v", got, x.want, err)
			}
		})
	}
}

func (c *cluster) bench(id string) (b api.Benchmark) {
	c.t.Helper()
	c.admin.ok("GET", "/benchmarks/"+id, nil, &b)
	return b
}

func (c *cluster) benchDone(id string, d time.Duration) (b api.Benchmark) {
	c.t.Helper()
	eventually(c.t, d, "压测结束", func() bool { b = c.bench(id); return !b.FinishedAt.IsZero() })
	return b
}

func autoInput(dep string) api.BenchmarkInput {
	return api.BenchmarkInput{Deployment: dep, Mode: api.BenchAuto, LevelSeconds: 20, WarmupSeconds: ptr(5), MaxConcurrency: 64,
		Slo: []api.SloTarget{{Metric: api.SloTtft, Max: 2000}}}
}

// 自动找上限的全过程：流量经过网关，被测副本不接线上请求，结束后放回来；产出档案、余量和建议。
func TestBenchmarkAuto(t *testing.T) {
	t.Parallel()
	c, tool := benchCluster(t, 2)
	a := c.admin
	key := c.key(api.ApiKeyInput{Name: "app", Services: []string{"qwen"}})
	eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := c.chat(key, "qwen"); return code == 200 })

	var b api.Benchmark
	a.ok("POST", "/benchmarks", autoInput("demo"), &b)
	if b.State != api.BenchPending || b.Replica == "" || b.Shape != "合成 1024 → 256" {
		t.Fatalf("新建的压测不对：%+v", b)
	}
	a.fails(http.StatusConflict, "POST", "/benchmarks", autoInput("demo"))
	a.fails(http.StatusConflict, "DELETE", "/benchmarks/"+b.Id, nil)

	// 压测期间线上请求不中断，并且不会打到被测副本上。
	eventually(t, 15*time.Second, "副本被摘出", func() bool { return c.s.bench.held(b.Replica) && c.bench(b.Id).State == api.BenchRunning })
	eventually(t, 5*time.Second, "开始施压", func() bool { tool.mu.Lock(); defer tool.mu.Unlock(); return len(tool.loads) > 0 })
	for range 20 {
		if code, body := c.chat(key, "qwen"); code != 200 {
			t.Fatalf("压测期间线上请求失败：%d %s", code, body)
		}
	}
	tool.mu.Lock()
	temp := tool.keys[0]
	tool.mu.Unlock()

	b = c.benchDone(b.Id, 60*time.Second)
	if b.State != api.BenchSucceeded {
		t.Fatalf("压测没有成功：%s", b.Message)
	}
	t.Logf("%s；瓶颈 %+v；警告 %v", b.Message, b.Bottleneck, b.Warnings)
	for i, l := range b.Levels {
		t.Logf("第 %d 档 %s 并发 %g：%d 个请求，出错 %d，%.1f 次/秒，%.0f token/秒，TTFT P95 %.0f ms，达标 %v，goodput %.1f", i+1, l.Phase, l.Load, l.Requests, l.Errors, l.RequestRate, l.TokenRate, l.Ttft.P95, l.MeetsSlo, l.Goodput)
		if l.Errors > 0 || l.Requests == 0 || l.DeviceUtilization == 0 || l.ClientCpu == 0 || l.PeakKvUsage == 0 {
			t.Errorf("第 %d 档的数据不全：%+v", i+1, l)
		}
	}
	// 引擎同时只处理 4 个请求，再加并发吞吐不会上升。
	if b.SafeLevel == nil || b.Capacity.Concurrency < 3 || b.Capacity.Concurrency > 8 || b.Capacity.LowerBound {
		t.Errorf("安全容量不对：%+v", b.Capacity)
	}
	if last := b.Levels[len(b.Levels)-1]; last.Phase != api.LevelVerify {
		t.Errorf("最后一档不是复测：%s", last.Phase)
	}
	if b.Node != "gpu-02" {
		t.Errorf("压测工具应该在没有被测副本的节点上，实际在 %s", b.Node)
	}
	if len(tool.seeds) != len(tool.loads) {
		t.Errorf("%d 次运行只用了 %d 个随机种子", len(tool.loads), len(tool.seeds))
	}
	names := map[string]int{}
	for _, s := range b.Timeline {
		names[s.Name] = max(names[s.Name], len(s.Points))
	}
	for _, n := range []string{"kv_usage", "waiting", "tokens", "device_utilization", "client_cpu", "bench_requests", "bench_ttft"} {
		if names[n] < 5 {
			t.Errorf("时间轴缺少 %s：%v", n, names)
		}
	}

	// 副本放回转发，临时密钥失效。
	eventually(t, 10*time.Second, "副本放回转发", func() bool { return !c.s.bench.held(b.Replica) })
	eventually(t, 5*time.Second, "临时密钥失效", func() bool { code, _ := c.chat(temp, "demo"); return code == 401 })

	// 压测流量不计入用量和流量形状。
	var sent, used, others, shapes int64
	sent = 21 // 上面发出的线上请求，不算等网关就绪时的失败
	eventually(t, 90*time.Second, "线上请求的用量入库", func() bool {
		if err := c.s.db.QueryRow(t.Context(), `SELECT (SELECT coalesce(sum(requests),0) FROM usage_minutes WHERE service='qwen')::bigint,
			(SELECT coalesce(sum(requests),0) FROM usage_minutes WHERE service<>'qwen' OR key_id LIKE 'benchmark%')::bigint, (SELECT count(*) FROM traffic_shapes)`).Scan(&used, &others, &shapes); err != nil {
			t.Fatal(err)
		}
		return used >= sent && shapes >= sent
	})
	if others != 0 || shapes > used {
		t.Errorf("压测流量计入了用量或流量形状：线上 %d，其他 %d，形状 %d", used, others, shapes)
	}

	// 档案、余量和建议。
	var cp api.DeploymentCapacity
	a.ok("GET", "/deployments/demo/capacity?target="+strconv.FormatFloat(b.Capacity.TokenRate*3, 'f', 0, 64), nil, &cp)
	if len(cp.Profiles) != 1 || cp.Profile.Id != b.ProfileId || cp.Profile.Expired || cp.Profile.Device != "Fake 80GB × 1" {
		t.Fatalf("档案不对：%+v", cp)
	}
	if cp.Headroom == nil || cp.ReadyReplicas != 2 || cp.Capacity != 2*cp.PerReplica {
		t.Errorf("余量不对：%+v", cp)
	}
	// 3 倍单副本容量 ÷ 0.8 = 3.75，需要 4 个；多出的 2 个有地方放。
	if cp.Advice.Replicas != 4 || cp.Advice.Current != 2 || len(cp.Advice.Placements) != 2 {
		t.Errorf("建议不对：%+v", cp.Advice)
	}
	if n := len(c.replicas("demo")); n != 2 {
		t.Errorf("算建议时占用了资源，现在有 %d 个副本", n)
	}
	if d := c.deployment("demo"); d.Headroom == nil {
		t.Error("部署没有显示余量")
	}

	// 改了影响性能的参数后档案过期。
	d := c.deployment("demo")
	spec := d.Spec
	spec.Args = append(spec.Args, "--max-num-seqs=8")
	a.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Replicas: ptr(2), Spec: spec}, nil)
	eventually(t, 20*time.Second, "旧副本换完", func() bool {
		d := c.deployment("demo")
		return d.State == api.DepRunning && len(c.replicas("demo")) == 2
	})
	a.ok("GET", "/deployments/demo/capacity", nil, &cp)
	if len(cp.Profiles) != 1 || !cp.Profiles[0].Expired || !strings.Contains(cp.Profiles[0].ExpiredReason, "--max-num-seqs=8") || cp.Headroom != nil || !strings.Contains(cp.Message, "已过期") {
		t.Errorf("改参数后档案应该过期：%s %+v", cp.Message, cp.Profiles)
	}
}

func TestBenchmarkControls(t *testing.T) {
	t.Parallel()
	c, tool := benchCluster(t, 1)
	a := c.admin
	in := autoInput("demo")
	if s := a.fails(http.StatusConflict, "POST", "/benchmarks", in); !strings.Contains(s, "confirm_required") {
		t.Fatalf("只有一个副本时没有要求确认：%s", s)
	}
	for _, x := range []func(*api.BenchmarkInput){
		func(i *api.BenchmarkInput) { i.Deployment = "" },
		func(i *api.BenchmarkInput) { i.Service = "qwen" },
		func(i *api.BenchmarkInput) { i.Levels = []float64{1} },
		func(i *api.BenchmarkInput) { i.Mode = "x" },
		func(i *api.BenchmarkInput) { i.Mode = api.BenchRate },
		func(i *api.BenchmarkInput) { i.Mode, i.Levels = api.BenchConcurrency, []float64{1.5} },
		func(i *api.BenchmarkInput) { i.Slo = []api.SloTarget{{Metric: api.SloRtf, Max: 1}} },
		func(i *api.BenchmarkInput) { i.LevelSeconds = 1 },
		func(i *api.BenchmarkInput) { i.Load = api.BenchmarkLoad{Kind: api.LoadShape} },
	} {
		bad := in
		bad.Confirm = true
		x(&bad)
		a.fails(http.StatusBadRequest, "POST", "/benchmarks", bad)
	}

	// 取消：立即停下，副本放回转发。
	in.Confirm, in.LevelSeconds = true, 600
	var b api.Benchmark
	a.ok("POST", "/benchmarks", in, &b)
	eventually(t, 15*time.Second, "开始施压", func() bool { tool.mu.Lock(); defer tool.mu.Unlock(); return len(tool.loads) > 1 })
	begin := time.Now()
	a.ok("POST", "/benchmarks/"+b.Id+"/cancel", nil, &b)
	if b.State != api.BenchCancelled || time.Since(begin) > 5*time.Second {
		t.Fatalf("取消后是 %s，用了 %s", b.State, time.Since(begin))
	}
	if tool.cut != 1 || c.s.bench.held(b.Replica) {
		t.Errorf("取消后没有清理：停止指令 %d 次", tool.cut)
	}
	a.fails(http.StatusConflict, "POST", "/benchmarks/"+b.Id+"/cancel", nil)
	key := c.key(api.ApiKeyInput{Name: "app", Services: []string{"qwen"}})
	eventually(t, 5*time.Second, "线上请求恢复", func() bool { code, _ := c.chat(key, "qwen"); return code == 200 })
	tool.mu.Lock()
	tool.stop, tool.cut = make(chan struct{}), 0
	tool.mu.Unlock()

	// 固定请求率压整个服务：要确认；经过服务的分流，不产出单副本档案。
	svc := api.BenchmarkInput{Service: "qwen", Mode: api.BenchRate, Levels: []float64{20, 5}, LevelSeconds: 20, WarmupSeconds: ptr(0)}
	a.fails(http.StatusConflict, "POST", "/benchmarks", svc)
	svc.Confirm = true
	a.ok("POST", "/benchmarks", svc, &b)
	b = c.benchDone(b.Id, 40*time.Second)
	if b.State != api.BenchSucceeded || len(b.Levels) != 2 || b.Levels[0].Load != 5 || b.ProfileId != "" || b.Replica != "" {
		t.Fatalf("压服务的结果不对：%+v", b)
	}
	if r := b.Levels[1].RequestRate; r < 14 || r > 22 {
		t.Errorf("请求率 20 实测 %.1f", r)
	}

	// 回归压测沿用原来的输入，并逐项对比。
	base := b.Id
	a.ok("POST", "/benchmarks", api.BenchmarkInput{Mode: api.BenchAuto, Baseline: base, Confirm: true}, &b)
	b = c.benchDone(b.Id, 40*time.Second)
	if b.Mode != api.BenchRate || len(b.Levels) != 2 || len(b.Comparison) < 4 {
		t.Fatalf("回归压测不对：%+v", b)
	}

	// 线上流量形状：样本不够时说明原因，够了就用。
	shape := api.BenchmarkInput{Deployment: "demo", Mode: api.BenchConcurrency, Levels: []float64{2}, LevelSeconds: 20, WarmupSeconds: ptr(0), Confirm: true, Load: api.BenchmarkLoad{Kind: api.LoadShape}}
	if _, err := c.s.db.Exec(t.Context(), `INSERT INTO traffic_shapes (time, service, deployment, input_tokens, output_tokens, stream) SELECT now(), 'qwen', 'demo', 900+i, 120, true FROM generate_series(1,40) i`); err != nil {
		t.Fatal(err)
	}
	a.ok("POST", "/benchmarks", shape, &b)
	b = c.benchDone(b.Id, 40*time.Second)
	if b.State != api.BenchSucceeded || !strings.HasPrefix(b.Shape, "线上流量") || b.ProfileId == "" {
		t.Fatalf("按流量形状压测不对：%s %s", b.Message, b.Shape)
	}
	var list []api.Benchmark
	a.ok("GET", "/benchmarks?deployment=demo", nil, &list)
	if len(list) != 2 || len(list[0].Timeline) != 0 {
		t.Errorf("列表不对：%d 条", len(list))
	}

	// 部署删除后仍能查看；删除压测时档案一起删除。
	a.ok("DELETE", "/services/qwen", nil, nil)
	a.ok("DELETE", "/deployments/demo?force=true", nil, nil)
	if v := c.bench(b.Id); len(v.Timeline) == 0 || len(v.Levels) != 1 {
		t.Error("部署删除后看不到时间轴")
	}
	a.ok("DELETE", "/benchmarks/"+b.Id, nil, nil)
	var ps []api.CapacityProfile
	a.ok("GET", "/capacity-profiles", nil, &ps)
	if len(ps) != 0 {
		t.Errorf("档案没有跟着删除：%+v", ps)
	}
}

// 中途出问题：副本重启、主实例切换都要给出原因，并把副本放回去；其他项目的人看不到。
func TestBenchmarkInterrupted(t *testing.T) {
	t.Parallel()
	c, tool := benchCluster(t, 2)
	a := c.admin
	in := autoInput("demo")
	in.LevelSeconds = 30
	var b api.Benchmark
	a.ok("POST", "/benchmarks", in, &b)
	eventually(t, 15*time.Second, "开始施压", func() bool { tool.mu.Lock(); defer tool.mu.Unlock(); return len(tool.loads) > 1 })
	a.ok("POST", "/deployments/demo/replicas/"+b.Replica+"/restart", nil, nil)
	b = c.benchDone(b.Id, 40*time.Second)
	if b.State != api.BenchFailed || !strings.Contains(b.Message, "被测的") || c.s.bench.held(b.Replica) {
		t.Fatalf("副本重启后应该中断并说明原因：%s %s", b.State, b.Message)
	}

	if _, err := c.s.db.Exec(t.Context(), `UPDATE benchmarks SET state='running', doc=doc||'{"state":"running"}' WHERE id=$1`, b.Id); err != nil {
		t.Fatal(err)
	}
	if err := c.s.failStale(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b = c.bench(b.Id); b.State != api.BenchFailed || !strings.Contains(b.Message, "重启或切换") {
		t.Fatalf("上一任没做完的压测应该标为失败：%s %s", b.State, b.Message)
	}

	a.ok("POST", "/projects", api.ProjectInput{Name: "red"}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "ruby", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"red"}}, nil)
	ruby := c.login("ruby", "initial-password")
	for _, x := range [][2]string{{"GET", "/benchmarks/" + b.Id}, {"DELETE", "/benchmarks/" + b.Id}, {"POST", "/benchmarks/" + b.Id + "/cancel"}, {"GET", "/deployments/demo/capacity"}} {
		ruby.fails(http.StatusNotFound, x[0], x[1], nil)
	}
	ruby.fails(http.StatusNotFound, "POST", "/benchmarks", in)
	ruby.fails(http.StatusNotFound, "POST", "/benchmarks", api.BenchmarkInput{Mode: api.BenchAuto, Baseline: b.Id})
	var list []api.Benchmark
	if ruby.ok("GET", "/benchmarks", nil, &list); len(list) != 0 {
		t.Errorf("看到了其他项目的压测：%+v", list)
	}
}

// 恢复备份或重启后，库里“进行中”的压测由新的主实例标为失败，不会一直挂着，也不会挡住新的压测。
func TestBenchmarkAfterRestore(t *testing.T) {
	t.Parallel()
	db, dir := testdb.URL(t), t.TempDir()
	a := startInstance(t, db, dir)
	if _, err := a.s.db.Exec(t.Context(), `INSERT INTO benchmarks (id, project, deployment, state, doc) VALUES ('old', 'default', 'demo', 'running', '{"id":"old","state":"running","mode":"auto","type":"chat","levels":[],"createdAt":"2026-12-23T00:00:00Z"}')`); err != nil {
		t.Fatal(err)
	}
	a.stop()
	b := startInstance(t, db, dir)
	waitFor(t, 15*time.Second, "标为失败", func() bool {
		v, err := b.s.benchmark(t.Context(), "old")
		return err == nil && v.State == api.BenchFailed && strings.Contains(v.Message, "中断") && !v.FinishedAt.IsZero()
	})
}
