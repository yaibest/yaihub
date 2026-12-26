// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// 自定义预设：项目内共用，别的项目看不到；YAML 和接口等价；改和删都不影响已有的部署。
func TestCustomPresets(t *testing.T) { // 2-H8
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.node(simnode.Config{Name: "gpu-01", Devices: 2})
	a := c.admin
	for _, p := range []string{"red", "blue"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p}, nil)
	}
	a.ok("POST", "/users", api.UserInput{Name: "ruby", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"red"}}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "bob", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"blue"}}, nil)
	ruby, bob := c.login("ruby", "initial-password"), c.login("bob", "initial-password")
	names := func(x *client) (out []string) {
		var ps []api.Preset
		x.ok("GET", "/presets", nil, &ps)
		for _, p := range ps {
			if p.Project != "" {
				out = append(out, p.Name)
			}
		}
		return out
	}

	in := api.PresetInput{Name: "support", Spec: api.PresetSpec{Title: "客服", Values: map[string]string{"context_length": "16384", "max_concurrency": "32"}}}
	var p api.Preset
	ruby.ok("POST", "/presets", in, &p)
	if p.Project != "red" || p.Version != 1 || p.CreatedBy != "ruby" || p.Concurrency != defaultPresetConcurrency {
		t.Errorf("新建的预设：%+v", p)
	}
	if got := names(ruby); !slices.Equal(got, []string{"support"}) {
		t.Errorf("自己项目里看到 %v", got)
	}
	if got := names(bob); len(got) != 0 {
		t.Errorf("别的项目看到了 %v", got)
	}
	bob.fails(http.StatusNotFound, "PUT", "/presets/support", in)
	bob.fails(http.StatusNotFound, "DELETE", "/presets/support", nil)
	if msg := bob.fails(http.StatusConflict, "POST", "/presets", in); strings.Contains(msg, "red") {
		t.Errorf("名字冲突时透露了归属：%s", msg)
	}
	var es []api.Event
	if bob.ok("GET", "/events?object=preset/support", nil, &es); len(es) != 0 {
		t.Errorf("别的项目看到了预设的事件：%+v", es)
	}

	// 推荐时只能用本项目的预设。
	rec := func(project string) api.RecommendInput {
		return api.RecommendInput{Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/x"}, Preset: "support", Project: project}
	}
	ruby.ok("POST", "/deployments/recommend", rec("red"), nil)
	bob.fails(http.StatusNotFound, "POST", "/deployments/recommend", rec("blue"))
	a.fails(http.StatusNotFound, "POST", "/deployments/recommend", rec("blue"))

	for msg, sp := range map[string]api.PresetInput{
		"内置预设":   {Name: "general", Spec: in.Spec},
		"values": {Name: "x"},
		"key":    {Name: "x", Spec: api.PresetSpec{Values: map[string]string{"--max-model-len": "1"}}},
		"换行":     {Name: "x", Spec: api.PresetSpec{Values: map[string]string{"context_length": "1\n--trust-remote-code"}}},
	} {
		if code, b := ruby.do("POST", "/presets", sp); code < 400 || !strings.Contains(string(b), msg) {
			t.Errorf("应拒绝并提到“%s”：%d %s", msg, code, b)
		}
	}
	a.fails(http.StatusBadRequest, "DELETE", "/presets/general", nil)

	// YAML 和接口是同一份：内容没变就是不变，改了显示差异。
	doc := "kind: Preset\nname: support\ntitle: 客服\nvalues: { context_length: \"%\", max_concurrency: \"32\" }\n"
	var r api.ApplyResult
	ruby.ok("POST", "/apply", api.ApplyInput{Yaml: strings.Replace(doc, "%", "16384", 1)}, &r)
	if len(r.Items) != 1 || r.Items[0].Action != "unchanged" {
		t.Errorf("内容没变：%+v", r)
	}
	ruby.ok("POST", "/apply", api.ApplyInput{Yaml: strings.Replace(doc, "%", "8192", 1)}, &r)
	if len(r.Items) != 1 || r.Items[0].Action != "update" || len(r.Items[0].Changes) != 1 {
		t.Errorf("改了上下文：%+v", r)
	}
	bob.fails(http.StatusConflict, "POST", "/apply", api.ApplyInput{Yaml: strings.Replace(doc, "%", "4096", 1)})
	in.Version = 1
	ruby.fails(http.StatusConflict, "PUT", "/presets/support", in) // 已经是第 2 版
	in.Version = 2
	if ruby.ok("PUT", "/presets/support", in, &p); p.Version != 3 || p.Values["context_length"] != "16384" {
		t.Errorf("修改后：%+v", p)
	}
	ruby.ok("DELETE", "/presets/support", nil, nil)
	if got := names(ruby); len(got) != 0 {
		t.Errorf("删除后还有 %v", got)
	}

	// 项目删除时一起删。
	a.ok("POST", "/presets", api.PresetInput{Name: "tmp", Project: "blue", Spec: in.Spec}, nil)
	a.ok("DELETE", "/projects/blue", nil, nil)
	if got := names(a); len(got) != 0 {
		t.Errorf("项目删除后还有 %v", got)
	}
}

// 从命令导入：结果能原样提交；不执行命令，也不创建部署；名字沿用原来的模型名并避开重复。
func TestImportCommandAPI(t *testing.T) { // 2-H9
	t.Parallel()
	c := newCluster(t, nil)
	c.node(simnode.Config{Name: "gpu-01", Devices: 2})
	in := api.CommandInput{Command: "docker run --gpus all -v /data:/m -e HF_TOKEN=hf_abc vllm/vllm-openai:v0.35.0 --model /m/qwen --served-model-name qwen -tp 2 --max-model-len 8192"}
	var out api.ImportedCommand
	c.admin.ok("POST", "/deployments/import-command", in, &out)
	sp := out.Input.Spec
	if out.Input.Name != "qwen" || out.Service != "qwen" || sp.Model.Id != "/data/qwen" || sp.Resources.Layout.Tp != 2 || len(out.Notes) != 1 {
		t.Errorf("解析结果：%+v", out)
	}
	var ds []api.Deployment
	if c.admin.ok("GET", "/deployments", nil, &ds); len(ds) != 0 {
		t.Fatalf("只应解析，却建了部署：%+v", ds)
	}
	c.admin.ok("POST", "/deployments/preview", out.Input, nil)
	c.admin.ok("POST", "/deployments", out.Input, nil)
	if c.admin.ok("POST", "/deployments/import-command", in, &out); out.Input.Name != "qwen-2" || out.Service != "qwen" {
		t.Errorf("名字没有避开已有的部署：%s，服务 %s", out.Input.Name, out.Service)
	}
	if msg := c.admin.fails(http.StatusBadRequest, "POST", "/deployments/import-command", api.CommandInput{Command: "ollama run x"}); !strings.Contains(msg, "vllm serve") {
		t.Errorf("应说明支持哪些命令：%s", msg)
	}
}
