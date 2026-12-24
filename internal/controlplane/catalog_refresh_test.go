// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// 远程引擎目录默认关闭；签名不对就拒绝；第一次只给差异，带着摘要确认后才生效。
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
	sign := func(key ed25519.PrivateKey, image string) *SignedCatalog {
		p, _ := json.Marshal(CatalogPayload{Engines: []string{strings.Replace(string(tmpl), "ghcr.io/yaibest/yaihub-fake-engine:dev", image, 1)}})
		return &SignedCatalog{Payload: string(p), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, p))}
	}
	var served atomic.Pointer[SignedCatalog]
	var hits atomic.Int32
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(served.Load())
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
	bad := sign(priv, "example.com/fake:v1")
	bad.Payload = strings.Replace(bad.Payload, "example.com/fake:v1", "example.com/fake:evil", 1)
	served.Store(bad)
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
}
