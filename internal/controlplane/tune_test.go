// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
	"github.com/yaibest/yaihub/test/simnode"
)

// tuneCluster 有一台 devices 张卡的节点，部署 demo 同时处理 2 个请求；假引擎按 --max-num-seqs 决定能同时处理几个。
func tuneCluster(t *testing.T, devices int) (*cluster, *simnode.Node, *loadTool) {
	c := newCluster(t, nil)
	c.s.tune.tick = 50 * time.Millisecond
	c.fakeEngine()
	c.startGateway()
	tool := newLoadTool()
	n := c.node(simnode.Config{Name: "gpu-01", Devices: devices, Engines: true, Metrics: true, Command: tool.command, EngineArgs: func(args []string, e *engine.Config) {
		e.TTFT, e.TokenInterval, e.MaxRunning = 30*time.Millisecond, 5*time.Millisecond, 2
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--max-num-seqs="); ok {
				e.MaxRunning, _ = strconv.Atoi(v)
			}
		}
	}})
	sp := localSpec()
	sp.Args = []string{"--max-num-seqs=2"}
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", Replicas: ptr(1), Spec: sp}, nil)
	c.waitState("demo", api.DepRunning)
	return c, n, tool
}

func tuneInput(values ...string) api.TuningInput {
	in := api.TuningInput{Deployment: "demo", LevelSeconds: 10, WarmupSeconds: ptr(5), MaxConcurrency: 16, Slo: []api.SloTarget{{Metric: api.SloTtft, Max: 400}}}
	for _, v := range values {
		in.Candidates = append(in.Candidates, api.TuningCandidateInput{Values: map[string]string{"max_concurrency": v}})
	}
	return in
}

func (c *cluster) tuning(id string) (t api.Tuning) {
	c.t.Helper()
	c.admin.ok("GET", "/tunings/"+id, nil, &t)
	return t
}

func (c *cluster) tuneDone(id string) (t api.Tuning) {
	c.t.Helper()
	eventually(c.t, 90*time.Second, "调优结束", func() bool { t = c.tuning(id); return !t.FinishedAt.IsZero() })
	return t
}

// noTemps 等临时部署都清掉，并确认原来的部署没动过。
func (c *cluster) noTemps(revision int) {
	c.t.Helper()
	eventually(c.t, 10*time.Second, "临时部署清掉", func() bool {
		var ds []api.Deployment
		c.admin.ok("GET", "/deployments", nil, &ds)
		return len(ds) == 1 && ds[0].Name == "demo" && ds[0].Revision == revision
	})
}

// 全过程：先看计划，再试三组；一组起不来也接着试；推荐吞吐最高的，用上后产生新修订。
func TestTuning(t *testing.T) { // 2-H10
	t.Parallel()
	c, n, _ := tuneCluster(t, 2)
	a := c.admin

	var plan api.Tuning
	dry := tuneInput()
	dry.DryRun = true
	a.ok("POST", "/tunings", dry, &plan)
	if len(plan.Candidates) != 2 || plan.Candidates[1].Title != "最大并发请求 8" || plan.EstimatedMinutes == 0 || plan.Placement.Node != "gpu-01" || plan.Message != "" {
		t.Fatalf("计划不对：%+v", plan)
	}
	var list []api.Tuning
	if a.ok("GET", "/tunings", nil, &list); len(list) != 0 {
		t.Fatalf("只看计划时不应落库：%+v", list)
	}

	n.Fail("demo-tune-2", &api.Diagnosis{Code: "oom", Title: "显存不足", Matched: []string{"CUDA out of memory"}})
	var tn api.Tuning
	a.ok("POST", "/tunings", tuneInput("4", "8"), &tn)
	a.fails(http.StatusConflict, "POST", "/tunings", tuneInput("4"))
	a.fails(http.StatusConflict, "DELETE", "/tunings/"+tn.Id, nil)
	eventually(t, 10*time.Second, "第一组开始压测", func() bool { return c.tuning(tn.Id).Candidates[0].State == api.TuneMeasuring })
	tn = c.tuneDone(tn.Id)
	if tn.State != api.BenchSucceeded || len(tn.Candidates) != 3 {
		t.Fatalf("调优没有成功：%s %+v", tn.Message, tn.Candidates)
	}
	t.Log(tn.Message)
	for i, x := range tn.Candidates {
		t.Logf("%d %s：%s %s %+v", i, x.Title, x.State, x.Message, x.Capacity)
		if x.Deployment != "" {
			t.Errorf("第 %d 组的临时部署还记着：%s", i+1, x.Deployment)
		}
	}
	if x := tn.Candidates[1]; x.State != api.TuneFailed || !strings.Contains(x.Message, "显存不足") {
		t.Errorf("起不来的一组应写明原因：%+v", x)
	}
	if tn.Best == nil || *tn.Best != 2 || tn.Candidates[2].Gain == nil || *tn.Candidates[2].Gain < 50 || !strings.Contains(tn.Message, "推荐“最大并发请求 8”") || !strings.Contains(tn.Message, "1 组没有结果") {
		t.Errorf("推荐不对：%s", tn.Message)
	}
	c.noTemps(1)

	a.fails(http.StatusBadRequest, "POST", "/tunings/"+tn.Id+"/apply", api.TuningApply{Index: 1})
	a.fails(http.StatusBadRequest, "POST", "/tunings/"+tn.Id+"/apply", api.TuningApply{Index: 9})
	var d api.Deployment
	a.ok("POST", "/tunings/"+tn.Id+"/apply", api.TuningApply{Index: 2}, &d)
	if d.Revision != 2 || !slices.Equal(d.Spec.Args, []string{"--max-num-seqs=8"}) {
		t.Errorf("应产生新修订：%d %v", d.Revision, d.Spec.Args)
	}
	a.fails(http.StatusConflict, "POST", "/tunings/"+tn.Id+"/apply", api.TuningApply{Index: 2}) // 部署已经改过
	a.ok("DELETE", "/tunings/"+tn.Id, nil, nil)
	a.fails(http.StatusNotFound, "GET", "/tunings/"+tn.Id, nil)
}

// 没有空闲的卡就不开始，也不停线上的副本；写错的组当场指出。
func TestTuningRejects(t *testing.T) { // 2-H10
	t.Parallel()
	c, _, _ := tuneCluster(t, 1)
	a := c.admin
	a.fails(http.StatusConflict, "POST", "/tunings", tuneInput("8"))
	dry := tuneInput("8")
	dry.DryRun = true
	var plan api.Tuning
	if a.ok("POST", "/tunings", dry, &plan); !strings.Contains(plan.Message, "现在不能开始") {
		t.Errorf("计划里应说明没有卡：%q", plan.Message)
	}
	a.fails(http.StatusNotFound, "POST", "/tunings", api.TuningInput{Deployment: "nobody"})
	for name, in := range map[string]api.TuningInput{
		"和现在一样":  tuneInput("2"),
		"重复":     tuneInput("4", "4"),
		"太多组":    tuneInput("3", "4", "5", "6", "7", "8"),
		"空值":     tuneInput(""),
		"引擎没有":   {Deployment: "demo", Candidates: []api.TuningCandidateInput{{Values: map[string]string{"warp": "9"}}}},
		"线上流量分布": {Deployment: "demo", Load: api.BenchmarkLoad{Kind: api.LoadShape}},
	} {
		in.DryRun = true
		if code, _ := a.do("POST", "/tunings", in); code != http.StatusBadRequest {
			t.Errorf("%s：状态码 %d", name, code)
		}
	}

	a.ok("POST", "/projects", api.ProjectInput{Name: "red"}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "ruby", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"red"}}, nil)
	ruby := c.login("ruby", "initial-password")
	if _, err := c.s.db.Exec(t.Context(), `INSERT INTO tunings (id, project, deployment, state, doc) VALUES ('old', 'default', 'demo', 'succeeded', '{"id":"old","deployment":"demo","state":"succeeded","candidates":[],"warnings":[],"createdAt":"2026-12-23T00:00:00Z"}')`); err != nil {
		t.Fatal(err)
	}
	for _, x := range [][2]string{{"GET", "/tunings/old"}, {"DELETE", "/tunings/old"}, {"POST", "/tunings/old/cancel"}, {"POST", "/tunings/old/apply"}} {
		ruby.fails(http.StatusNotFound, x[0], x[1], nil)
	}
	ruby.fails(http.StatusNotFound, "POST", "/tunings", tuneInput("8"))
	var list []api.Tuning
	if ruby.ok("GET", "/tunings", nil, &list); len(list) != 0 {
		t.Errorf("看到了其他项目的调优：%+v", list)
	}
}

// 取消时压测停下、临时部署清掉；控制面重启后，没做完的标为失败，留下的临时部署也清掉。
func TestTuningInterrupted(t *testing.T) { // 2-H10
	t.Parallel()
	c, _, tool := tuneCluster(t, 2)
	a := c.admin
	in := tuneInput("8")
	in.LevelSeconds = 60
	var tn api.Tuning
	a.ok("POST", "/tunings", in, &tn)
	eventually(t, 20*time.Second, "开始施压", func() bool { tool.mu.Lock(); defer tool.mu.Unlock(); return len(tool.loads) > 1 })
	a.ok("POST", "/tunings/"+tn.Id+"/cancel", nil, &tn)
	if tn.State != api.BenchCancelled || tn.Candidates[0].State != api.TuneSkipped || tn.Candidates[1].State != api.TuneSkipped {
		t.Fatalf("应该已取消：%+v", tn)
	}
	c.noTemps(1)
	a.fails(http.StatusConflict, "POST", "/tunings/"+tn.Id+"/cancel", nil)
	var bs []api.Benchmark
	a.ok("GET", "/benchmarks", nil, &bs)
	if len(bs) != 1 || bs[0].State != api.BenchCancelled {
		t.Errorf("压测应该跟着取消：%+v", bs)
	}

	sp := localSpec()
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "demo-tune-1", Replicas: ptr(1), Spec: sp}, nil)
	if _, err := c.s.db.Exec(t.Context(), `UPDATE tunings SET state='running', doc=jsonb_set(doc||'{"state":"running"}', '{candidates,0}', doc->'candidates'->0||'{"state":"starting","deployment":"demo-tune-1"}') WHERE id=$1`, tn.Id); err != nil {
		t.Fatal(err)
	}
	if err := c.s.failStaleTunings(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tn = c.tuning(tn.Id); tn.State != api.BenchFailed || !strings.Contains(tn.Message, "中断") {
		t.Errorf("上一任没做完的应标为失败：%+v", tn)
	}
	c.noTemps(1)
}

func TestConcludeTuning(t *testing.T) { // 2-H10
	mk := func(rates ...float64) *api.Tuning {
		tn := &api.Tuning{State: api.BenchSucceeded}
		for i, r := range rates {
			c := api.TuningCandidate{Title: "第" + strconv.Itoa(i) + "组", State: api.TuneFailed}
			if r > 0 {
				c.State, c.Capacity.TokenRate = api.TuneDone, r
			}
			tn.Candidates = append(tn.Candidates, c)
		}
		return tn
	}
	for name, x := range map[string]struct {
		in   *api.Tuning
		best int
		msg  string
	}{
		"明显更好":     {mk(100, 90, 130), 2, "推荐“第2组”，吞吐比现在多 30%"},
		"差不多就不换":   {mk(100, 103), 0, "现在的配置已经够好：最好的一组吞吐只多 3%"},
		"现在的最好":    {mk(100, 90), 0, "现在的配置就是最好的"},
		"现在的没有测出来": {mk(0, 90), 1, "推荐“第1组”。现在的配置没有测出结果，算不出提升；有 1 组没有结果"},
		"都没有结果":    {mk(0, 0), -1, "没有一组测出结果，原因见各组的说明"},
	} {
		concludeTuning(x.in)
		best := -1
		if x.in.Best != nil {
			best = *x.in.Best
		}
		if best != x.best || x.in.Message != x.msg || (best < 0) != (x.in.State == api.BenchFailed) {
			t.Errorf("%s：选了 %d，%s", name, best, x.in.Message)
		}
	}
}
