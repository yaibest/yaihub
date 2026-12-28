// SPDX-License-Identifier: Apache-2.0

//go:build online

package controlplane

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/test/simnode"
)

const (
	hubSite   = "https://huggingface.co"
	followers = 1000 // 关注的人不少于这么多的机构，才算官方发布者
	topModels = 20
)

type listedModel struct {
	ID        string    `json:"id"`
	Downloads int64     `json:"downloads"`
	Created   time.Time `json:"createdAt"`
	Tags      []string  `json:"tags"`
}

// original 判断是不是原版的对话模型：别人改过的、量化的、换了格式的都不算。
func (m *listedModel) original() bool {
	org, _, _ := strings.Cut(m.ID, "/")
	if !slices.Contains(m.Tags, "conversational") || slices.Contains(m.Tags, "gguf") || slices.Contains(m.Tags, "mlx") {
		return false
	}
	for _, t := range m.Tags {
		if base, ok := strings.CutPrefix(t, "base_model:"); ok {
			kind, repo, two := strings.Cut(base, ":")
			if !two {
				repo = base
			}
			if two && kind == "quantized" || !strings.HasPrefix(repo, org+"/") {
				return false
			}
		}
	}
	return true
}

func hubGet(path string) ([]byte, int, error) {
	hc := &http.Client{Timeout: 60 * time.Second}
	var last error
	for i := range 4 {
		time.Sleep(time.Duration(i*i) * time.Second)
		resp, err := hc.Get(hubSite + path)
		if err != nil {
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			last = fmt.Errorf("%s：%s %w", path, resp.Status, err)
			continue
		}
		return b, resp.StatusCode, nil
	}
	return nil, 0, last
}

// newChatModels 列出一年内发布、由机构发布的原版对话模型，下载多的在前。
func newChatModels() ([]listedModel, error) {
	var all []listedModel
	for _, task := range []string{"text-generation", "image-text-to-text"} {
		q := url.Values{"pipeline_tag": {task}, "sort": {"downloads"}, "direction": {"-1"}, "limit": {"1000"}, "expand[]": {"downloads", "createdAt", "tags"}}
		b, code, err := hubGet("/api/models?" + q.Encode())
		if err != nil || code != http.StatusOK {
			return nil, fmt.Errorf("查不到模型：%d %w", code, err)
		}
		var ms []listedModel
		if err := json.Unmarshal(b, &ms); err != nil {
			return nil, err
		}
		all = append(all, ms...)
	}
	slices.SortFunc(all, func(a, b listedModel) int { return int(b.Downloads - a.Downloads) })
	official := map[string]bool{}
	var out []listedModel
	for _, m := range all {
		if len(out) == 3*topModels {
			break
		}
		if time.Since(m.Created) > 365*24*time.Hour || !m.original() {
			continue
		}
		org, _, _ := strings.Cut(m.ID, "/")
		if _, known := official[org]; !known {
			b, code, err := hubGet("/api/organizations/" + url.PathEscape(org) + "/overview")
			if err != nil {
				return nil, err
			}
			var o struct {
				Followers int `json:"numFollowers"`
			}
			if code == http.StatusOK { // 个人账号是 404
				if err := json.Unmarshal(b, &o); err != nil {
					return nil, err
				}
			}
			official[org] = o.Followers >= followers
		}
		if official[org] {
			out = append(out, m)
		}
	}
	return out, nil
}

// modelCards 取模型说明，同时取 6 份。要先申请授权的读不到，跳过。
func modelCards(models []listedModel) (map[string]string, error) {
	var g errgroup.Group
	g.SetLimit(6)
	var mu sync.Mutex
	out := map[string]string{}
	for _, m := range models {
		g.Go(func() error {
			b, code, err := hubGet("/" + m.ID + "/resolve/main/README.md")
			if err == nil && code == http.StatusOK {
				mu.Lock()
				out[m.ID] = string(b)
				mu.Unlock()
			}
			return err
		})
	}
	return out, g.Wait()
}

// 联网核对新模型有没有启动方式，每次发版前运行：make check-launch。用真的 Hugging Face 和真的官方配方网站，大约一分钟。
func TestLaunchCoverage(t *testing.T) { // 2-J7
	c := newCluster(t, nil)
	a := c.admin
	for i := range 2 {
		c.node(simnode.Config{Name: fmt.Sprintf("gpu-%02d", i+1), Devices: 8, Card: &api.Device{Vendor: h200.Vendor, Model: h200.Model, MemoryBytes: h200.Memory, ComputeCapability: h200.Compute}})
	}
	var models []listedModel
	var texts map[string]string
	var failed error
	var wg sync.WaitGroup
	wg.Go(func() {
		if models, failed = newChatModels(); failed == nil {
			texts, failed = modelCards(models)
		}
	})

	// 走平台自己的更新过程：官方改了格式，这里会失败。
	a.ok("POST", "/recipes/upstream/refresh", nil, nil)
	var u api.UpstreamRecipes
	eventually(t, 10*time.Minute, "更新官方配方", func() bool {
		a.ok("GET", "/recipes/upstream", nil, &u)
		return !u.CheckedAt.IsZero() && !u.Refreshing
	})
	t.Logf("官方配方 %d 份，这次变了 %d 份", u.Count, u.Changed)
	if u.Problem != "" {
		t.Errorf("更新官方配方：%s", u.Problem)
	}
	if wg.Wait(); failed != nil {
		t.Fatal(failed)
	}
	if len(models) < topModels {
		t.Fatalf("只找到 %d 个新模型", len(models))
	}

	covered := 0
	for i, m := range models[:topModels] {
		var r api.Recommendation
		code, body := a.do("POST", "/deployments/recommend", api.RecommendInput{Model: api.ModelRef{Source: api.SourceHuggingFace, Id: m.ID}})
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &r); err != nil {
				t.Fatal(err)
			}
		}
		how := string(r.Launch.Kind) + " " + r.Launch.Problem
		switch {
		case code != http.StatusOK:
			how = "失败：" + string(body)
		case r.Launch.Kind == api.LaunchOfficial || r.Launch.Kind == api.LaunchBuiltin:
			covered++
		case len(r.Commands) > 0:
			covered++
			how = fmt.Sprintf("模型说明里有 %d 条命令", len(r.Commands))
		default:
			how = "没有"
		}
		t.Logf("%2d %s（%s 发布，下载 %d 万）：%s", i+1, m.ID, m.Created.Format(time.DateOnly), m.Downloads/10000, how)
	}
	t.Logf("%d 个新模型里 %d 个有启动方式", topModels, covered)
	if covered < topModels-1 {
		t.Errorf("应至少 %d 个", topModels-1)
	}

	// 模型说明里写的命令认得出多少。
	evs := []*api.EngineVersionSpec{builtinEngine(t, "vllm"), builtinEngine(t, "sglang")}
	serve := regexp.MustCompile(`(?m)^\s*(\$ )?(vllm serve|python3? -m (sglang.launch_server|vllm.entrypoints.openai.api_server)|sglang serve)\s`)
	written, known := 0, 0
	for id, text := range texts {
		for _, block := range codeBlock.FindAllStringSubmatch(strings.ReplaceAll(text, "\r\n", "\n"), -1) {
			if !serve.MatchString(block[1]) {
				continue
			}
			written++
			if len(commandsIn("```\n"+block[1]+"```\n", evs)) > 0 {
				known++
			} else {
				_, err := catalog.ImportCommand(block[1], evs)
				t.Logf("认不出 %s 的命令（%v）：\n%s", id, err, block[1])
			}
		}
	}
	t.Logf("%d 份模型说明里写了 %d 段启动命令，认得出 %d 段", len(texts), written, known)
	if known*100 < written*95 {
		t.Errorf("应至少认得出 95%%")
	}
}
