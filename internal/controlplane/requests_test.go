// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
	"github.com/yaibest/yaihub/test/simnode"
)

// 失败的和慢的请求，按编号查得到由谁处理、卡在哪一步；里面没有提示词；别的项目的人看不到。
func TestRequestLogs(t *testing.T) { // 2-K2
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.startGateway()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 8, Engines: true, EngineArgs: func(_ []string, e *engine.Config) { e.TTFT = 150 * time.Millisecond }})
	for _, p := range []string{"red", "blue"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p}, nil)
		a.ok("POST", "/users", api.UserInput{Name: p + "-user", Role: api.RoleOperator, Password: "initial-password", Projects: []string{p}}, nil)
	}
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "red-dep", Project: "red", Replicas: ptr(1), Spec: localSpec()}, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "red-svc", Project: "red", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "red-dep", Weight: 100}}}}, nil)
	red, blue := c.key(api.ApiKeyInput{Name: "red-key", Project: "red"}), c.key(api.ApiKeyInput{Name: "blue-key", Project: "blue"})
	c.waitState("red-dep", api.DepRunning)
	eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := c.chat(red, "red-svc"); return code == 200 })
	const prompt = "不能记下来的提示词"
	send := func(id, key, model, more string) (int, string) {
		req, _ := http.NewRequest("POST", c.gw+"/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]%s}`, model, prompt, more)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Id", id)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if got := resp.Header.Get("X-Request-Id"); got != id {
			t.Fatalf("响应头里的编号是 %q，应为 %q", got, id)
		}
		return resp.StatusCode, string(b)
	}
	if code, b := send("bad-1", blue, "red-svc", ""); code != 404 || !strings.Contains(b, "（请求编号 bad-1）") {
		t.Fatal(code, b)
	}
	if code, b := send("anon-1", "yk-nobody", "red-svc", ""); code != 401 || !strings.Contains(b, "（请求编号 anon-1）") {
		t.Fatal(code, b)
	}
	find := func(x *client, query string) (out api.RequestList) {
		t.Helper()
		x.ok("GET", "/requests?"+query, nil, &out)
		return out
	}
	eventually(t, 10*time.Second, "失败的查得到", func() bool { return find(a, "id=bad-1").Total == 1 && find(a, "id=anon-1").Total == 1 })
	x := find(a, "id=bad-1").Items[0]
	if x.KeyName != "blue-key" || x.Project != "blue" || x.Service != "" || x.Model != "red-svc" || x.Status != 404 || x.Code != "model_not_found" || x.Stage != api.StageRoute || x.Gateway != "gw-1" || x.Endpoint != "/v1/chat/completions" || x.LatencyMs <= 0 {
		t.Errorf("%+v", x)
	}
	if x := find(a, "id=anon-1").Items[0]; x.Key != "" || x.Project != "" || x.Stage != api.StageAuth || x.Status != 401 {
		t.Errorf("%+v", x)
	}
	// 新的门槛下发之后，慢的也记。
	c.settings(func(g *api.GlobalSettings) { g.SlowRequestSeconds = 0.1 })
	eventually(t, 15*time.Second, "慢的查得到", func() bool {
		send("slow-1", red, "red-svc", "")
		return find(a, "id=slow-1").Total > 0
	})
	x = find(a, "id=slow-1").Items[0]
	if x.KeyName != "red-key" || x.Service != "red-svc" || x.Deployment != "red-dep" || x.Replica != 1 || x.ReplicaId == "" || x.Attempts != 1 || x.Status != 200 || x.Code != "" || x.Stage != api.StageWait || x.Stages["wait"] < 100 || x.OutputTokens != 8 {
		t.Errorf("%+v", x)
	}

	// 和用量一样按项目分；密钥不对的只有管理员看得到。
	redUser, blueUser := c.login("red-user", "initial-password"), c.login("blue-user", "initial-password")
	for _, q := range []struct {
		who  *client
		id   string
		want int
	}{{redUser, "slow-1", 1}, {blueUser, "slow-1", 0}, {redUser, "bad-1", 0}, {blueUser, "bad-1", 1}, {redUser, "anon-1", 0}, {blueUser, "anon-1", 0}} {
		if n := find(q.who, "id="+q.id).Total; (n > 0) != (q.want > 0) {
			t.Errorf("%s 查 %s 得到 %d 条", map[*client]string{redUser: "red", blueUser: "blue"}[q.who], q.id, n)
		}
	}
	if _, b := blueUser.do("GET", "/requests?limit=1000", nil); strings.Contains(string(b), "red-key") || strings.Contains(string(b), "red-dep") {
		t.Errorf("看到了别的项目的请求：%s", b)
	}
	// 按条件筛选。
	for q, ok := range map[string]func(api.RequestLog) bool{
		"kind=failed":        func(x api.RequestLog) bool { return x.Code != "" },
		"kind=slow":          func(x api.RequestLog) bool { return x.Code == "" },
		"service=red-svc":    func(x api.RequestLog) bool { return x.Service == "red-svc" },
		"deployment=red-dep": func(x api.RequestLog) bool { return x.Deployment == "red-dep" },
		"project=blue":       func(x api.RequestLog) bool { return x.Project == "blue" },
		"key=" + x.Key:       func(y api.RequestLog) bool { return y.Key == x.Key },
	} {
		l := find(a, q)
		if len(l.Items) == 0 || l.Total != len(l.Items) {
			t.Errorf("%s：%d 条，共 %d", q, len(l.Items), l.Total)
		}
		for _, x := range l.Items {
			if !ok(x) {
				t.Errorf("%s 里混进了 %+v", q, x)
			}
		}
	}
	if l := find(a, "until="+url.QueryEscape(time.Now().Add(-time.Hour).Format(time.RFC3339))); l.Total != 0 {
		t.Error("时间范围没有生效", l.Total)
	}
	if l, all := find(a, "limit=1&offset=1"), find(a, ""); len(l.Items) != 1 || l.Total != all.Total || l.Items[0].Id != all.Items[1].Id {
		t.Errorf("分页不对：%+v", l)
	}
	a.fails(http.StatusBadRequest, "GET", "/requests?kind=x", nil)
	var dump string
	if err := c.s.db.QueryRow(t.Context(), `SELECT string_agg(l::text, ' ') FROM request_logs l`).Scan(&dump); err != nil || strings.Contains(dump, "提示词") {
		t.Errorf("记录里有提示词：%v %s", err, dump)
	}
}

// 同一批重复上报只存一次；太旧的不存；超过上限的只计数，按项目分。
func TestSaveRequests(t *testing.T) { // 2-K2
	t.Parallel()
	c := newCluster(t, nil)
	a := c.admin
	a.ok("POST", "/projects", api.ProjectInput{Name: "red"}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "ruby", Role: api.RoleViewer, Password: "initial-password", Projects: []string{"red"}}, nil)
	var k api.ApiKeyCreated
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "red-key", Project: "red"}, &k)
	now := time.Now()
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	b := &pb.UsageBatch{BatchId: "b1", Requests: []*pb.RequestLog{
		{UnixMs: at(0), Id: "a", KeyId: k.ApiKey.Id, Status: 500, Code: "x", Stage: "wait"},
		{UnixMs: at(-3 * 24 * time.Hour), Id: "b", Status: 200, Stage: "wait"},
		{UnixMs: at(-8 * 24 * time.Hour), Id: "old", Status: 500, Code: "x", Stage: "wait"},
		{UnixMs: at(24 * time.Hour), Id: "future", Status: 500, Code: "x", Stage: "wait"},
	}, Omitted: []*pb.OmittedRequests{{Minute: now.Unix() / 60, KeyId: k.ApiKey.Id, Failed: 5, Slow: 2}, {Minute: now.Unix() / 60, Failed: 7}, {Minute: now.Unix()/60 - 60*48, KeyId: k.ApiKey.Id, Failed: 100}}}
	for range 2 {
		if _, err := c.s.saveUsage(t.Context(), "gw", b); err != nil {
			t.Fatal(err)
		}
	}
	b.BatchId = "b2"
	b.Requests = nil
	if _, err := c.s.saveUsage(t.Context(), "gw", b); err != nil {
		t.Fatal(err)
	}
	var l api.RequestList
	a.ok("GET", "/requests", nil, &l)
	if l.Total != 2 || l.OmittedFailed != 24 || l.OmittedSlow != 4 {
		t.Errorf("%+v", l)
	}
	a.ok("GET", "/requests?since="+url.QueryEscape(now.AddDate(0, 0, -30).Format(time.RFC3339)), nil, &l)
	if l.Total != 3 || l.OmittedFailed != 224 {
		t.Errorf("%+v", l)
	}
	l = api.RequestList{}
	c.login("ruby", "initial-password").ok("GET", "/requests", nil, &l)
	if l.Total != 1 || l.OmittedFailed != 10 || l.Items[0].Id != "a" {
		t.Errorf("%+v", l)
	}
	if err := c.s.cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
}
