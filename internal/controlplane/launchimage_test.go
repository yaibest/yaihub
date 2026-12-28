// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
)

func TestLaunchImage(t *testing.T) { // 2-J6
	no, use := false, true
	for name, c := range map[string]struct {
		image, need string
		nightly     bool
		have        string // 登记的引擎版本
		pasted      string // 命令里写的镜像
		choose      *bool
		want        string // 状态、用不用、镜像
		text        string
	}{
		"没写镜像，够新":         {need: "0.34.0", have: "0.35.0", want: "ok false vllm/vllm-openai:latest", text: "够新"},
		"没写镜像，也没写要求":      {have: "0.35.0", want: "ok false vllm/vllm-openai:latest"},
		"正式版本号，够新":        {image: "vllm/vllm-openai:v0.28.0", have: "0.35.0", want: "ok false vllm/vllm-openai:v0.28.0"},
		"太旧":              {image: "vllm/vllm-openai:latest", need: "0.36.0", have: "0.35.0", want: "old false vllm/vllm-openai:latest", text: "官方要求 0.36.0，登记的最新是 0.35.0"},
		"太旧，用官方的":         {need: "0.36.0", have: "0.35.0", choose: &use, want: "old true vllm/vllm-openai:latest", text: "其余配置沿用"},
		"只写了更新的标签":        {image: "vllm/vllm-openai:v0.36.1", have: "0.35.0", want: "old false vllm/vllm-openai:v0.36.1", text: "0.36.1"},
		"没登记版本号":          {need: "0.36.0", want: "unknown false vllm/vllm-openai:latest", text: "不知道够不够新"},
		"单独发布的":           {image: "vllm/vllm-openai:qwen4", need: "0.36.0", nightly: true, have: "0.35.0", want: "special true vllm/vllm-openai:qwen4", text: "单独发布"},
		"单独发布的，不用":        {image: "vllm/vllm-openai:qwen4", need: "0.36.0", have: "0.35.0", choose: &no, want: "special false vllm/vllm-openai:qwen4", text: "没有用"},
		"固定成摘要的":          {image: "vllm/vllm-openai@sha256:00", have: "0.35.0", want: "special true vllm/vllm-openai@sha256:00"},
		"nightly":         {image: "vllm/vllm-openai:nightly", need: "0.37.0", nightly: true, have: "0.35.0", want: "nightly true vllm/vllm-openai:nightly", text: "每天都在变"},
		"nightly 的内容已经发布": {image: "vllm/vllm-openai:nightly", need: "0.29.0", nightly: true, have: "0.35.0", want: "ok false vllm/vllm-openai:nightly"},
		"版本写成 nightly":    {need: "nightly", have: "0.35.0", want: "nightly true vllm/vllm-openai:nightly"},
		"换了域名":            {image: "example.cn/vllm/vllm-openai:v0.35.0", need: "0.35.0", have: "0.35.0", want: "foreign false example.cn/vllm/vllm-openai:v0.35.0", text: "不是引擎官方的镜像仓库，没有用它"},
		"写全了域名":           {image: "docker.io/vllm/vllm-openai:v0.35.0", have: "0.35.0", want: "ok false docker.io/vllm/vllm-openai:v0.35.0"},
		"别人的仓库":           {image: "someone/vllm-openai:qwen4", have: "0.35.0", want: "foreign false someone/vllm-openai:qwen4"},
		"别人的仓库，用户决定用":     {image: "someone/vllm-openai:qwen4", have: "0.35.0", choose: &use, want: "foreign true someone/vllm-openai:qwen4", text: "请确认来源"},
		"命令里写的":           {need: "0.34.0", have: "0.35.0", pasted: "vllm/vllm-openai:v0.36.0", want: "special true vllm/vllm-openai:v0.36.0", text: "命令里写的镜像"},
		"命令里写的 nightly":   {have: "0.35.0", pasted: "vllm/vllm-openai:nightly", want: "nightly true vllm/vllm-openai:nightly"},
		"命令里写的别人的":        {have: "0.35.0", pasted: "example.cn/a/vllm:1", want: "foreign true example.cn/a/vllm:1", text: "命令里写的镜像"},
	} {
		ev := *builtinEngine(t, "vllm")
		ev.Version = c.have
		l := newLaunchPlan(&ev, "o/m")
		l.useImage = c.choose
		if c.pasted != "" {
			l.pasted = &catalog.Imported{Image: c.pasted, Imaged: true}
		}
		m := l.image(&recipes.Composed{Image: c.image, Version: c.need, Nightly: c.nightly})
		if got := fmt.Sprintf("%s %v %s", m.State, m.Used, m.Image); got != c.want || !strings.Contains(m.Text, c.text) {
			t.Errorf("%s：得到 %s “%s”，应为 %s “%s”", name, got, m.Text, c.want, c.text)
		}
	}
	// 公司登记的引擎版本用自己的镜像仓库时，官方的仍然认。
	ev := *builtinEngine(t, "vllm")
	ev.Image = "hub.corp.example/ai/vllm:0.35.0"
	l := newLaunchPlan(&ev, "o/m")
	if m := l.image(&recipes.Composed{Image: "vllm/vllm-openai:qwen4"}); m.State != api.ImageSpecial {
		t.Errorf("官方的镜像没有认出来：%+v", m)
	}
	if m := newLaunchPlan(&ev, "o/m").image(nil); m != nil {
		t.Errorf("没有官方配方时不该有：%+v", m)
	}
}

const family = `{"hf_id":"o/big","meta":{"title":"Big","date_updated":"2026-12-01"},"model":{"model_id":"o/big"},
 "variants":{"default":{"precision":"bf16","vram_minimum_gb":140},"fp8":{"model_id":"o/big-FP8","precision":"fp8","vram_minimum_gb":72,"label":"FP8"},
  "awq":{"model_id":"x/big-AWQ","precision":"int4","vram_minimum_gb":22},"nvfp4":{"model_id":"x/big-NVFP4","precision":"nvfp4","vram_minimum_gb":20,"supported_hardware":["b200"]},
  "tiny":{"model_id":"x/big-2bit","precision":"int2","vram_minimum_gb":12}},
 "recommended_command":{"hardware":"h200","strategy":"single_node_tp","variant":"fp8","argv":["vllm","serve","o/big-FP8"],"hardware_profile":{"brand":"NVIDIA","generation":"hopper","compute_arch":"sm90","display_name":"H200","gpu_count":8,"vram_gb":1128}}}`

func TestSiblings(t *testing.T) { // 2-J6
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	r := parseRecipe(t, family)
	run := func(model string, n int, c recipes.Card, stuck bool) string {
		s := newSim(t, n)
		for _, d := range s.w.Nodes["n1"].Devices {
			d.Info.Model, d.Info.MemoryBytes, d.Info.ComputeCapability = c.Model, c.Memory, c.Compute
		}
		l := newLaunchPlan(builtinEngine(t, "vllm"), model)
		l.useOfficial(r, snap.Hardware, recipes.OfficialURL, nil)
		var out []string
		for _, x := range l.siblings([]*recipes.Recipe{r, r}, s.w.cards(Request{}), stuck) {
			o := x.Id + " " + string(x.Fit.State)
			if x.Recommended {
				o += " 官方推荐"
			}
			out = append(out, o)
		}
		return strings.Join(out, "，")
	}
	for name, c := range map[string]struct {
		got, want string
	}{
		"放不下时，放得下的按精度从高到低": {run("o/big", 1, rtx3090, true), "x/big-AWQ card，x/big-2bit card，o/big-FP8 none 官方推荐"},
		"几张卡合起来放得下":        {run("o/big", 4, rtx3090, true), "o/big-FP8 cards 官方推荐，x/big-AWQ card，x/big-2bit card"},
		"只在写明的卡上能用":        {run("o/big", 1, b200, true), "o/big-FP8 card 官方推荐，x/big-AWQ card，x/big-NVFP4 card，x/big-2bit card"},
		"放得下时只提示官方推荐的":     {run("o/big", 8, h200, false), "o/big-FP8 card 官方推荐"},
		"选的就是官方推荐的":        {run("o/big-FP8", 1, h200, false), ""},
	} {
		if c.got != c.want {
			t.Errorf("%s：得到 %s\n应为 %s", name, c.got, c.want)
		}
	}
	// 真的配方：不会列出重复的，也不会列出自己。
	n := 0
	for repo, rs := range snap.repos {
		for _, x := range rs[0].Siblings() {
			if x.MemoryGB <= 0 {
				t.Errorf("%s 没有写最少显存", x.Repo)
			}
		}
		if len(rs[0].Siblings()) > 1 {
			n++
		}
		_ = repo
	}
	if n < 100 {
		t.Errorf("有别的精度的只有 %d 个", n)
	}
	if slices.Contains(builtinRepos()["vllm"], "docker.io/vllm/vllm-openai") == false {
		t.Error("没有认出官方的镜像仓库")
	}
}
