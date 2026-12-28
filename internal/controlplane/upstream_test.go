// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/recipes"
)

// recipeSite 是一个假的官方配方网站，内容来自安装包里的快照，另外能加几份。
type recipeSite struct {
	mu    sync.Mutex
	files map[string][]byte
	seen  []string // 收到的请求：状态码和路径
	*httptest.Server
}

func newRecipeSite(t *testing.T) *recipeSite {
	t.Helper()
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	s := &recipeSite{files: map[string][]byte{}}
	hw, _ := json.Marshal(map[string]any{"hardware_profiles": snap.Hardware})
	s.files["/taxonomy.json"] = hw
	var ids []string
	for _, e := range snap.Recipes {
		ids = append(ids, e.ID)
		s.files["/"+e.ID+".json"] = e.Data
	}
	s.list(ids)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		b, ok := s.files[r.URL.Path]
		tag := fmt.Sprintf(`"%x"`, sha256.Sum256(b))
		code := http.StatusOK
		if !ok {
			code = http.StatusNotFound
		} else if r.Header.Get("If-None-Match") == tag {
			code = http.StatusNotModified
		}
		s.seen = append(s.seen, fmt.Sprint(code, " ", r.URL.Path))
		w.Header().Set("ETag", tag)
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *recipeSite) list(ids []string) {
	type item struct {
		ID   string `json:"hf_id"`
		JSON string `json:"json"`
	}
	var out []item
	for _, id := range ids {
		out = append(out, item{id, "/" + id + ".json"})
	}
	s.files["/models.json"], _ = json.Marshal(out)
}

func (s *recipeSite) set(path, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if body == "" {
		delete(s.files, path)
	} else {
		s.files[path] = []byte(body)
	}
}

func (s *recipeSite) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.seen
	s.seen = nil
	return out
}

const newRecipe = `{"hf_id":"New/Model-1","meta":{"title":"Model-1","date_updated":"2027-01-02"},"model":{"model_id":"New/Model-1","base_args":["--reasoning-parser","new1"]},
 "variants":{"default":{"precision":"bf16"},"fp8":{"precision":"fp8","model_id":"New/Model-1-FP8"}}}`

func TestUpstreamRecipes(t *testing.T) { // 2-J2
	t.Parallel()
	site := newRecipeSite(t)
	c := newCluster(t, nil)
	a := c.admin
	settings := func(edit func(*api.GlobalSettings)) {
		t.Helper()
		var g api.GlobalSettings
		a.ok("GET", "/settings", nil, &g)
		edit(&g)
		a.ok("PUT", "/settings", g, nil)
	}
	state := func() (u api.UpstreamRecipes) {
		t.Helper()
		a.ok("GET", "/recipes/upstream", nil, &u)
		return u
	}
	refresh := func() api.UpstreamRecipes {
		t.Helper()
		before := state().CheckedAt
		a.ok("POST", "/recipes/upstream/refresh", nil, nil)
		var u api.UpstreamRecipes
		eventually(t, 60*time.Second, "更新完成", func() bool {
			u = state()
			return !u.Refreshing && u.CheckedAt.After(before)
		})
		return u
	}
	titles := func(repo string) string {
		t.Helper()
		rs, hw, err := c.s.upstreamRecipes(t.Context(), repo)
		if err != nil || hw["h200"].Arch != "sm90" {
			t.Fatal(err, len(hw))
		}
		var out []string
		for _, r := range rs {
			out = append(out, r.ID+"@"+r.Meta.Updated)
		}
		return strings.Join(out, " ")
	}

	// 没有外网：用安装包里的快照。
	u := state()
	if !u.Enabled || !u.Snapshot || u.Count < 500 || u.UpdatedAt.IsZero() || u.Source != "https://recipes.vllm.ai" {
		t.Fatalf("应使用快照：%+v", u)
	}
	if got := titles("qwen/QWEN3.5-27b"); !strings.HasPrefix(got, "Qwen/Qwen3.5-27B@") {
		t.Fatalf("快照里找不到：%q", got)
	}
	if titles("New/Model-1") != "" {
		t.Fatal("还没更新就有了")
	}

	// 第一次更新：全部取一遍；新出的模型和它的量化版都能用了。
	settings(func(g *api.GlobalSettings) { g.RecipesUrl = site.URL + "/" })
	site.set("/New/Model-1.json", newRecipe)
	snap, _ := bundled()
	ids := []string{"New/Model-1"}
	for _, e := range snap.Recipes[:60] { // 少放一些，测试快一点；下面顺便验证清单骤减时不删
		ids = append(ids, e.ID)
	}
	site.mu.Lock()
	site.list(ids)
	site.mu.Unlock()
	c.s.recipesFast = 0
	u = refresh()
	if u.Snapshot || u.Source != site.URL || !strings.Contains(u.Problem, "没有删除本地的") || u.Count != len(snap.Recipes)+1 {
		t.Fatalf("更新后：%+v", u)
	}
	if titles("new/model-1") == "" || titles("New/Model-1-FP8") == "" || titles("Qwen/Qwen3.5-27B") == "" {
		t.Error("更新后找不到配方")
	}

	// 只留清单里的这些，再更新一次：没变的不重复下载，清单里没有的删掉。
	if _, err := c.s.db.Exec(t.Context(), `DELETE FROM upstream_recipes WHERE NOT id=ANY($1)`, ids[:50]); err != nil {
		t.Fatal(err)
	}
	site.mu.Lock()
	site.list(ids[:40])
	site.mu.Unlock()
	site.take()
	if u = refresh(); u.Problem != "" || u.Count != 40 || u.Changed != 0 {
		t.Fatalf("没有变化时：%+v", u)
	}
	same := 0
	for _, r := range site.take() {
		if strings.HasPrefix(r, "304 ") {
			same++
		} else if !strings.HasSuffix(r, "/models.json") && !strings.HasSuffix(r, "/taxonomy.json") {
			t.Errorf("没变的又下载了一遍：%s", r)
		}
	}
	if same != 40 {
		t.Errorf("应逐份核对有没有变，实际核对了 %d 份", same)
	}

	// 用的时候只查本地：识别、推荐、粘贴网页地址都不联系对方。
	a.do("POST", "/models/identify", api.ModelRef{Source: api.SourceLocal, Id: "/data/New/Model-1"})
	_ = titles("New/Model-1")
	if got := site.take(); len(got) != 0 {
		t.Errorf("对方能看出用户选了什么模型：%v", got)
	}

	// 内容坏了、断网、格式变了：继续用上一次的，并写明原因。
	good := titles("New/Model-1")
	site.set("/New/Model-1.json", `{"hf_id":"New/Model-1"`)
	if u = refresh(); !strings.Contains(u.Problem, "New/Model-1") || u.Count != 40 || titles("New/Model-1") != good {
		t.Errorf("一份坏了：%+v", u)
	}
	at := u.UpdatedAt
	site.set("/models.json", `{"version":2}`)
	if u = refresh(); !strings.Contains(u.Problem, "格式变了") || !u.UpdatedAt.Equal(at) || u.Count != 40 || titles("New/Model-1") != good {
		t.Errorf("清单格式变了：%+v", u)
	}
	site.Close()
	if u = refresh(); u.Problem == "" || !u.UpdatedAt.Equal(at) || titles("New/Model-1") != good {
		t.Errorf("断网：%+v", u)
	}

	// 可以关掉。
	settings(func(g *api.GlobalSettings) { g.RecipesOff = true })
	if u = state(); u.Enabled {
		t.Error("关掉后仍显示打开")
	}
	if code, _ := a.do("POST", "/recipes/upstream/refresh", nil); code != http.StatusBadRequest {
		t.Errorf("关掉后还能更新：%d", code)
	}
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.RecipesUrl = "ftp://x"
	if code, _ := a.do("PUT", "/settings", g); code != http.StatusBadRequest {
		t.Errorf("地址不对时应拒绝：%d", code)
	}
}

// 没有外网时用文件更新官方配方：只收新的，坏文件不动原来的。
func TestImportUpstreamRecipes(t *testing.T) { // 2-J1
	t.Parallel()
	c := newCluster(t, nil)
	c.settings(func(g *api.GlobalSettings) { g.RecipesOff = true })
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	send := func(b *recipes.Bundle) (int, string) {
		t.Helper()
		var buf bytes.Buffer
		if err := b.Write(&buf); err != nil {
			t.Fatal(err)
		}
		code, out := c.admin.do("POST", "/recipes/upstream/import", buf.Bytes())
		return code, string(out)
	}
	few := *snap.Bundle
	few.Recipes = few.Recipes[:3]
	few.Taken = snap.Taken.Add(-time.Hour)
	if code, out := send(&few); code != http.StatusBadRequest || !strings.Contains(out, "旧") {
		t.Fatalf("旧快照：%d %s", code, out)
	}
	if code, _ := c.admin.do("POST", "/recipes/upstream/import", []byte("hello")); code != http.StatusBadRequest {
		t.Fatalf("不是快照：%d", code)
	}
	bad := few
	bad.Taken = snap.Taken.Add(time.Hour)
	bad.Recipes = append(slices.Clone(few.Recipes), recipes.Entry{ID: "a/b", Data: json.RawMessage(`[]`)})
	if code, out := send(&bad); code != http.StatusBadRequest || !strings.Contains(out, "a/b") {
		t.Fatalf("有一份读不懂：%d %s", code, out)
	}
	few.Taken = snap.Taken.Add(time.Hour)
	if code, out := send(&few); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	var u api.UpstreamRecipes
	c.admin.ok("GET", "/recipes/upstream", nil, &u)
	if u.Snapshot || u.Count != 3 || !u.UpdatedAt.Equal(few.Taken) || u.Problem != "" {
		t.Fatalf("%+v", u)
	}
}
