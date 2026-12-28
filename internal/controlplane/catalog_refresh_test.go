// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/test/simnode"
)

// 远程目录默认关闭；签名不对就拒绝；第一次只给差异，带着摘要确认后才生效。
func TestCatalogRefresh(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	engine := func(image string) catalog.Files {
		return catalog.Files{"engines/fake.yaml": strings.Replace(string(tmpl), "ghcr.io/yaibest/yaihub-fake-engine:dev", image, 1)}
	}
	pack := func(key ed25519.PrivateKey, released time.Time, files catalog.Files) []byte {
		t.Helper()
		b, err := catalog.Sign(&catalog.Payload{Released: released, Files: files}, key)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sign := func(key ed25519.PrivateKey, image string) []byte { return pack(key, at, engine(image)) }
	var served atomic.Value
	var hits atomic.Int32
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(served.Load().([]byte))
	}))
	t.Cleanup(src.Close)

	c := newCluster(t, nil)
	refresh := func(confirm string) (out api.CatalogRefreshResult) {
		t.Helper()
		c.admin.ok("POST", "/engines/refresh", api.CatalogRefresh{Confirm: confirm}, &out)
		return out
	}
	image := func() string {
		t.Helper()
		code, b := c.admin.do("GET", "/engines/fake/versions/v1", nil)
		if code == http.StatusNotFound {
			return ""
		}
		var v api.EngineVersion
		if err := json.Unmarshal(b, &v); err != nil || code != http.StatusOK {
			t.Fatalf("%d %s", code, b)
		}
		return v.Spec.Image
	}

	// 默认关闭；只填地址不填公钥不允许。
	c.admin.fails(http.StatusBadRequest, "POST", "/engines/refresh", api.CatalogRefresh{})
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	g.CatalogUrl = src.URL
	c.admin.fails(http.StatusBadRequest, "PUT", "/settings", g)
	if hits.Load() != 0 {
		t.Fatal("没有开启时不应访问远程目录")
	}
	c.settings(func(g *api.GlobalSettings) {
		g.CatalogUrl, g.CatalogPublicKey = src.URL, base64.StdEncoding.EncodeToString(pub)
	})

	// 别人的签名、签完以后又改过的内容都拒绝。
	_, other, _ := ed25519.GenerateKey(nil)
	served.Store(sign(other, "example.com/fake:evil"))
	c.admin.fails(http.StatusBadRequest, "POST", "/engines/refresh", api.CatalogRefresh{})
	served.Store(bytes.Replace(sign(priv, "example.com/fake:v1"), []byte("example.com/fake:v1"), []byte("example.com/fake:evil"), 1))
	c.admin.fails(http.StatusBadRequest, "POST", "/engines/refresh", api.CatalogRefresh{})

	// 只看差异，不生效。
	served.Store(sign(priv, "example.com/fake:v1"))
	first := refresh("")
	if first.Applied || len(first.Changes) != 1 || first.Digest == "" || image() != "" {
		t.Fatalf("没有确认就不该生效：%+v，镜像 %q", first, image())
	}
	// 确认之前目录又变了，旧的摘要不能用。
	served.Store(sign(priv, "example.com/fake:v2"))
	if code, b := c.admin.do("POST", "/engines/refresh", api.CatalogRefresh{Confirm: first.Digest}); code < 400 || image() != "" {
		t.Fatalf("目录变了仍然生效：%d %s", code, b)
	}
	second := refresh("")
	if !refresh(second.Digest).Applied || image() != "example.com/fake:v2" {
		t.Fatalf("确认后没有生效，镜像 %q", image())
	}
	// 再查一次，没有差异。
	if again := refresh(""); len(again.Changes) != 0 {
		t.Fatalf("内容没变却有差异：%v", again.Changes)
	}

	// 每天的检查只记下来，不生效。
	served.Store(pack(priv, at.Add(time.Minute), engine("example.com/fake:v3")))
	if err := c.s.checkCatalog(t.Context()); err != nil {
		t.Fatal(err)
	}
	var st api.CatalogStatus
	c.admin.ok("GET", "/catalog", nil, &st)
	if !st.Enabled || !st.Updated || !st.Released.Equal(at) || len(st.Changes) != 1 || st.CheckedAt.IsZero() || image() != "example.com/fake:v2" {
		t.Fatalf("检查之后：%+v，镜像 %q", st, image())
	}
	// 连不上时写明原因。
	src.Close()
	if err := c.s.checkCatalog(t.Context()); err == nil {
		t.Fatal("连不上应当报错")
	}
	if c.admin.ok("GET", "/catalog", nil, &st); st.Problem == "" {
		t.Fatalf("没有写明原因：%+v", st)
	}
}

// 配方、诊断规则、压测工具和引擎版本一起更新；离线时用文件；重启后仍然有效；旧的不能盖新的。
func TestCatalogImport(t *testing.T) { // 2-J1
	t.Parallel()
	pub, priv, _ := ed25519.GenerateKey(nil)
	c := newCluster(t, nil)
	c.settings(func(g *api.GlobalSettings) { // 离线环境只填公钥，不填地址
		g.CatalogPublicKey = base64.StdEncoding.EncodeToString(pub)
	})
	node := c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	built := catalog.Builtin()
	at, err := catalog.Released()
	if err != nil {
		t.Fatal(err)
	}
	pack := func(released time.Time, files catalog.Files) string {
		t.Helper()
		b, err := catalog.Sign(&catalog.Payload{Released: released, Files: files}, priv)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	files := catalog.Files{}
	for k, v := range built {
		files[k] = v
	}
	edit := func(name, old, fresh string) {
		t.Helper()
		if !strings.Contains(files[name], old) {
			t.Fatalf("%s 里没有 %q", name, old)
		}
		files[name] = strings.Replace(files[name], old, fresh, 1)
	}
	var vllm string
	for k, v := range built.In(catalog.DirEngines) {
		if ev, err := catalog.ParseEngineVersion([]byte(v)); err == nil && ev.Engine == "vllm" {
			vllm = k
			edit(k, "image: "+ev.Image, "image: example.com/vllm:patched")
			if !strings.Contains(files[k], "example.com/vllm:patched") {
				t.Fatal(k)
			}
			break
		}
	}
	edit("recipes/llm.yaml", "title: DeepSeek-R1 和蒸馏版", "title: 改过名的配方")
	edit("diagnosis/default.yaml", "title: 启动超时", "title: 新的启动超时")
	files["prices/a.yaml"] = "x: 1"

	send := func(text, confirm string) (out api.CatalogRefreshResult) {
		t.Helper()
		c.admin.ok("POST", "/engines/refresh", api.CatalogRefresh{Catalog: text, Confirm: confirm}, &out)
		return out
	}
	recipe := func(title string) bool {
		var rs []api.Recipe
		c.admin.ok("GET", "/recipes", nil, &rs)
		return slices.ContainsFunc(rs, func(r api.Recipe) bool { return r.Title == title })
	}
	spec, _ := catalog.ParseEngineVersion([]byte(built[vllm]))
	image := func() string {
		var v api.EngineVersion
		c.admin.ok("GET", "/engines/vllm/versions/"+spec.Name, nil, &v)
		return v.Spec.Image
	}

	text := pack(at.Add(time.Hour), files)
	seen := send(text, "")
	all := strings.Join(seen.Changes, "\n")
	for _, want := range []string{"更新引擎版本 vllm " + spec.Name, "模型配方：新增 改过名的配方；去掉 DeepSeek-R1 和蒸馏版", "诊断规则：新增 新的启动超时；去掉 启动超时", "跳过 prices/a.yaml"} {
		if !strings.Contains(all, want) {
			t.Errorf("差别里没有 %q：\n%s", want, all)
		}
	}
	if len(seen.Changes) != 4 || recipe("改过名的配方") {
		t.Fatalf("确认之前：%s", all)
	}
	if !send(text, seen.Digest).Applied || !recipe("改过名的配方") || image() != "example.com/vllm:patched" {
		t.Fatalf("确认之后没有生效，镜像 %q", image())
	}
	eventually(t, 5*time.Second, "诊断规则发到节点", func() bool {
		m := node.Manifest()
		return m.GetDiagnosisReleased() == at.Add(time.Hour).Unix() && strings.Contains(strings.Join(m.GetDiagnosis(), ""), "新的启动超时")
	})

	// 重启以后仍然是更新来的，不会被安装包里的旧内容盖回去。
	restart := func() {
		t.Helper()
		if err := c.s.loadCatalog(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := c.s.seedEngines(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	if !recipe("改过名的配方") || image() != "example.com/vllm:patched" {
		t.Fatalf("重启后变回去了，镜像 %q", image())
	}

	// 旧的目录签名也是对的，但不能用它换回去；看不懂的提示升级平台。
	code, b := c.admin.do("POST", "/engines/refresh", api.CatalogRefresh{Catalog: pack(at, built)})
	if code != http.StatusBadRequest || !strings.Contains(string(b), "旧") {
		t.Fatalf("旧目录：%d %s", code, b)
	}
	code, b = c.admin.do("POST", "/engines/refresh", api.CatalogRefresh{Catalog: pack(at.Add(2*time.Hour), catalog.Files{"recipes/llm.yaml": "kind: ModelRecipes\nfuture: 1\n"})})
	if code != http.StatusBadRequest || !strings.Contains(string(b), "升级平台") {
		t.Fatalf("看不懂的目录：%d %s", code, b)
	}

	// 只带一类时，别的沿用上次更新来的。
	part := pack(at.Add(3*time.Hour), catalog.Files{"diagnosis/default.yaml": built["diagnosis/default.yaml"]})
	if !send(part, send(part, "").Digest).Applied {
		t.Fatal("没有生效")
	}
	if restart(); !recipe("改过名的配方") || image() != "example.com/vllm:patched" {
		t.Fatal("没有带的几类也变了")
	}

	// 装了更新的平台：安装包里的更新，用安装包的。
	if _, err := c.s.db.Exec(t.Context(), `UPDATE catalog_state SET released=$1`, at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if restart(); recipe("改过名的配方") || image() != spec.Image {
		t.Fatalf("应当换成安装包里的，镜像 %q", image())
	}
	if released, rules := c.s.catalog.Load().diagnosis(); released != 0 || rules != nil {
		t.Error("用安装包自带的时候，不用给节点发诊断规则")
	}

	// 自己登记的同名版本不动。
	c.fakeEngine()
	tmpl, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	mine := pack(at.Add(4*time.Hour), catalog.Files{"engines/fake.yaml": string(tmpl)})
	code, b = c.admin.do("POST", "/engines/refresh", api.CatalogRefresh{Catalog: mine})
	if code != http.StatusOK || !strings.Contains(string(b), "已有同名的自定义版本") {
		t.Fatalf("同名的自定义版本：%d %s", code, b)
	}
}
