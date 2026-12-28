// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

func TestPolicy(t *testing.T) {
	no := false
	p := &Policy{AllowedRegistries: []string{"docker.io/vllm"}, AllowedHostPaths: []string{"/data/models"}, AllowRemoteCode: &no}
	if p.checkImage("vllm/vllm-openai:v1") != nil || p.checkImage("docker.io/vllmx/a:1") == nil || p.checkImage("quay.io/vllm/a:1") == nil {
		t.Error("镜像仓库前缀判断不对")
	}
	if p.checkRemoteCode(true) == nil || p.checkRemoteCode(false) != nil || (&Policy{}).checkRemoteCode(true) != nil {
		t.Error("远程代码判断不对")
	}
	for dir, ok := range map[string]bool{"/data/models/a": true, "/data/models": true, "/data/modelsx": false, "/data/models/../x": false, "/etc": false, "relative": false, "/": false} {
		if err := p.checkHostPath(dir, "/var/lib/yaihub"); (err == nil) != ok {
			t.Errorf("%s：%v", dir, err)
		}
	}
	open := &Policy{}
	for dir, ok := range map[string]bool{"/mnt/x": true, "/var/lib/yaihub": false, "/var/lib": false, "/var/lib/yaihub/models/a": true, "/var/lib/yaihub/state": false, "/var/run/docker.sock": false, "/usr/share": false} {
		if err := open.checkHostPath(dir, "/var/lib/yaihub"); (err == nil) != ok {
			t.Errorf("%s：%v", dir, err)
		}
	}
	f := filepath.Join(t.TempDir(), "policy.yaml")
	if _, err := loadPolicy(f); err != nil {
		t.Errorf("没有策略文件时应当放行：%v", err)
	}
	if err := os.WriteFile(f, []byte(PolicyExample), 0o600); err != nil {
		t.Fatal(err)
	}
	if q, err := loadPolicy(f); err != nil || len(q.AllowedRegistries) != 2 {
		t.Errorf("示例不能解析：%v", err)
	}
	_ = os.WriteFile(f, []byte("kind: NodePolicy\ntypo: 1\n"), 0o600)
	if _, err := loadPolicy(f); err == nil {
		t.Error("写错的策略应当报错，而不是放行")
	}
}

func TestPorts(t *testing.T) {
	for _, s := range []string{"1-2", "30000-20000", "abc", "20000", "60000-70000"} {
		if _, err := parsePorts(s, defaultReplicaPorts); err == nil {
			t.Errorf("%q 应当不合法", s)
		}
	}
	r, _ := parsePorts("20000-20002", "")
	free := func(p int) bool { return p != 20001 }
	if p, err := pickPort(r, map[int]bool{20000: true}, nil, free); err != nil || p != 20002 {
		t.Errorf("得到 %d %v", p, err)
	}
	if _, err := pickPort(r, map[int]bool{20000: true}, map[int]bool{20002: true}, free); !errors.Is(err, errNoPort) {
		t.Errorf("应当用完：%v", err)
	}
	d, _ := parsePorts("25000-25040", "")
	if p, err := pickDist(d, nil, nil, func(p int) bool { return p != 25007 }); err != nil || p != 25016 {
		t.Errorf("一段里有端口被占用时应跳过整段：%d %v", p, err)
	}
	if _, err := pickDist(d, map[int]bool{25000: true, 25016: true}, nil, func(int) bool { return true }); err == nil {
		t.Error("剩余不足一段时应当报错")
	}
}

func TestNodeName(t *testing.T) {
	for host, want := range map[string]string{"gpu-01": "gpu-01", "sxc4090D": "sxc4090d", "GPU_01.corp": "gpu_01.corp", "-机房 A1-": "a1", strings.Repeat("a", 62) + "--b": strings.Repeat("a", 62)} {
		if got := nodeName(host); got != want {
			t.Errorf("%s：%s，应为 %s", host, got, want)
		}
	}
}

func TestSuggestPorts(t *testing.T) {
	eph := portRange{32768, 60999}
	for _, c := range []struct {
		busy      []int
		eph       portRange
		rep, dist string
	}{
		{nil, eph, "20000-21999", "22000-24999"},
		{[]int{20000}, eph, "21000-22999", "23000-25999"},
		{[]int{22255, 26379}, eph, "27000-28999", "29000-31999"},
		{[]int{22255, 26379, 30000}, eph, "10000-11999", "12000-14999"},
		{[]int{10288, 13307, 15432, 19001, 22255, 22280, 26379, 28080}, eph, "20000-20799", "20800-21999"}, // 放不下 5000 个
		{[]int{20500, 21500, 22500, 24500, 25500, 26500, 27500, 28500, 29500, 10500, 11500, 12500, 13500, 14500, 15500}, eph, "23000-23399", "23400-23999"},
		{nil, portRange{1024, 65535}, "", ""},
	} {
		busy := map[int]bool{}
		for _, p := range c.busy {
			busy[p] = true
		}
		if r, d := suggestPorts(busy, c.eph); r != c.rep || d != c.dist {
			t.Errorf("%v：%s %s", c.busy, r, d)
		}
	}
	for list, want := range map[string]bool{"": false, "20000-29999": true, "8080,20000-24999,25000-29999": true, "20000-24999": false, "20001-29999": false} {
		if portsReserved(list, portRange{20000, 29999}) != want {
			t.Errorf("%q", list)
		}
	}
}

func TestLoopback(t *testing.T) {
	for hex, want := range map[string]bool{
		"0100007F": true, "3500007F": true, "00000000": false, "7F01A8C0": false,
		"00000000000000000000000001000000": true, "00000000000000000000000000000000": false, "0000000000000000FFFF00000100007F": true, "0000000000000000FFFF00007301A8C0": false,
	} {
		if loopback(hex) != want {
			t.Errorf("%s 应为 %v", hex, want)
		}
	}
}

func TestSelectFiles(t *testing.T) {
	var in []remoteFile
	for _, p := range []string{"config.json", "model.safetensors", "pytorch_model.bin", "README.md", "onnx/model.onnx", "tokenizer.json", "sub/x.safetensors"} {
		in = append(in, remoteFile{Path: p})
	}
	names := func(fs []remoteFile) (out []string) {
		for _, f := range fs {
			out = append(out, f.Path)
		}
		return
	}
	if got := names(selectFiles(in, nil, nil)); !slices.Equal(got, []string{"config.json", "model.safetensors", "tokenizer.json", "sub/x.safetensors"}) {
		t.Errorf("默认规则：%v", got)
	}
	if got := names(selectFiles(in[2:3], nil, nil)); len(got) != 1 {
		t.Errorf("没有 safetensors 时应当下载 bin：%v", got)
	}
	if got := names(selectFiles(in, []string{"*.json"}, []string{"tok*"})); !slices.Equal(got, []string{"config.json"}) {
		t.Errorf("include/exclude：%v", got)
	}
	var pipe []remoteFile // 组件式仓库
	for _, p := range []string{"model_index.json", "flux.safetensors", "unet/m.safetensors", "unet/m.fp16.safetensors", "vae/m.fp16.safetensors"} {
		pipe = append(pipe, remoteFile{Path: p})
	}
	if got := names(selectFiles(pipe, nil, nil)); !slices.Equal(got, []string{"model_index.json", "unet/m.safetensors", "vae/m.fp16.safetensors"}) {
		t.Errorf("组件式仓库：%v", got)
	}
	if got := names(selectFiles(pipe, []string{"flux.*"}, nil)); !slices.Equal(got, []string{"flux.safetensors"}) {
		t.Errorf("写明要的照样下载：%v", got)
	}
	for p, ok := range map[string]bool{"a/b": true, "../a": false, "/a": false, "a/../../b": false, "": false, `a\b`: false} {
		if safePath(p) != ok {
			t.Errorf("safePath(%q)", p)
		}
	}
}

func testModels(t *testing.T) (*models, dirs) {
	t.Helper()
	d := dirs{t.TempDir()}
	if err := d.init(); err != nil {
		t.Fatal(err)
	}
	px, err := newProxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(px.close)
	m, err := newModels(d, &helpers{proxy: px})
	if err != nil {
		t.Fatal(err)
	}
	return m, d
}

// imported 导入一个小模型，返回标识和目录。
func imported(t *testing.T, m *models, name string) (string, string) {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "config.json"), []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := api.ModelRef{Source: api.SourceImported, Id: name, Revision: "v1"}
	id := wire.ModelID(ref)
	if err := importDir(t.Context(), src, m.dir, id, ref, func(int64, int64) {}); err != nil {
		t.Fatal(err)
	}
	if err := m.adoptImport(id, ref); err != nil {
		t.Fatal(err)
	}
	dir, _ := m.path(id)
	return id, dir
}

func TestCache(t *testing.T) {
	m, d := testModels(t)
	old, _ := imported(t, m, "a/old")
	used, _ := imported(t, m, "a/used")
	pinned, _ := imported(t, m, "a/pinned")
	mounted, mdir := imported(t, m, "a/mounted")
	fresh, _ := imported(t, m, "a/fresh")
	all := func(int64, int64) bool { return false } // 一直不够，能删的都删
	m.clean(t.Context(), all)
	if _, ok := m.path(old); !ok {
		t.Fatal("收到清单之前不应清理任何缓存")
	}
	m.configure(&pb.Manifest{PinnedModels: []string{pinned}}, api.EnvSettings{})
	m.mounted = func(context.Context) (map[string]bool, error) { return map[string]bool{mdir: true}, nil }
	if !m.hold(used) {
		t.Fatal("登记使用失败")
	}
	m.entries[old].lastUsed = time.Now().Add(-time.Hour)
	n := 0
	m.clean(t.Context(), func(int64, int64) bool { n++; return n > 1 })
	if _, ok := m.path(old); ok {
		t.Error("应当先清理最久未使用的")
	}
	if _, ok := m.path(fresh); !ok {
		t.Error("空间够了就应当停止清理")
	}
	m.clean(t.Context(), all)
	for name, id := range map[string]string{"使用中": used, "固定": pinned, "容器正在挂载": mounted} {
		if _, ok := m.path(id); !ok {
			t.Errorf("%s的缓存被清理了", name)
		}
	}
	if m.remove(t.Context(), used, true) == nil {
		t.Error("使用中的缓存不能删除，即使是手动")
	}
	m.mounted = func(context.Context) (map[string]bool, error) { return nil, errors.New("docker 连不上") }
	if m.remove(t.Context(), pinned, true) == nil {
		t.Error("无法确认是否在使用时不应删除")
	}

	// 重启后从磁盘恢复；损坏能查出来。
	again, err := newModels(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, ok := again.path(pinned)
	if !ok {
		t.Fatal("重启后没有恢复索引")
	}
	if err := again.verify(t.Context(), pinned); err != nil {
		t.Errorf("完好的缓存校验失败：%v", err)
	}
	_ = os.Chmod(filepath.Join(dir, "config.json"), 0o600)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("a/PINNED"), 0o600); err != nil {
		t.Fatal(err)
	}
	if again.verify(t.Context(), pinned) == nil {
		t.Error("没有发现被改动的文件")
	}
	if _, ok := again.path(pinned); ok {
		t.Error("损坏的缓存不应再被使用")
	}
}

func TestImportSymlink(t *testing.T) {
	m, _ := testModels(t)
	src, secret := t.TempDir(), filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(secret, []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(src, "real"), []byte("ok"), 0o600)
	_ = os.Symlink("real", filepath.Join(src, "inside"))
	ref := api.ModelRef{Source: api.SourceImported, Id: "a/b", Revision: "v1"}
	run := func() error {
		return importDir(t.Context(), src, m.dir, wire.ModelID(ref), ref, func(int64, int64) {})
	}
	_ = os.Symlink(secret, filepath.Join(src, "evil"))
	if err := run(); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("指向外部的符号链接应当拒绝：%v", err)
	}
	_ = os.Remove(filepath.Join(src, "evil"))
	if err := run(); err != nil {
		t.Fatalf("目录内的符号链接应当接受：%v", err)
	}
	if err := run(); err == nil {
		t.Error("同一版本不应覆盖")
	}
}

func TestVerifyFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x")
	_ = os.WriteFile(f, []byte("hello"), 0o600)
	s := sha256.Sum256([]byte("hello"))
	for _, c := range []struct {
		w  remoteFile
		ok bool
	}{
		{remoteFile{Size: 5, SHA256: hex.EncodeToString(s[:])}, true},
		{remoteFile{Size: 5, SHA256: strings.Repeat("0", 64)}, false},
		{remoteFile{Size: 4}, false},
		{remoteFile{Size: 5, GitSHA1: "b6fc4c620b67d95f953a5c1c1230aaab5db5a1b0"}, true}, // git hash-object
		{remoteFile{Size: 5, GitSHA1: strings.Repeat("0", 40)}, false},
	} {
		if _, err := verifyFile(t.Context(), f, c.w); (err == nil) != c.ok {
			t.Errorf("%+v：%v", c.w, err)
		}
	}
}

func TestProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat("x", 200<<10)) }))
	defer srv.Close()
	p, err := newProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	get := func(proxyURL string) (int, int, time.Duration) {
		u, _ := url.Parse(proxyURL)
		c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableKeepAlives: true}}
		start := time.Now()
		r, err := c.Get(strings.Replace(srv.URL, "127.0.0.1", "allowed.test", 1))
		if err != nil {
			return 0, 0, 0
		}
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, len(b), time.Since(start)
	}
	up, _ := url.Parse(srv.URL)
	if code, _, _ := get(p.url()); code != http.StatusForbidden {
		t.Errorf("没有配置的域名应当拒绝：%d", code)
	}
	// 上游代理直接指向测试服务器，顺便验证串接。
	p.configure(proxyConfig{hosts: []string{"*.test"}, httpProxy: "http://" + up.Host})
	if code, n, _ := get(p.url()); code != 200 || n != 200<<10 {
		t.Errorf("串接上游代理失败：%d %d", code, n)
	}
	if code, _, _ := get("http://" + p.ln.Addr().String()); code != http.StatusProxyAuthRequired {
		t.Errorf("没有密码应当拒绝：%d", code)
	}
	p.configure(proxyConfig{hosts: []string{"*.test"}, httpProxy: "http://" + up.Host, bytesPerS: 100 << 10})
	if _, n, d := get(p.url()); n != 200<<10 || d < time.Second {
		t.Errorf("限速没有生效：%d 字节用了 %s", n, d)
	}
	c := proxyConfig{httpProxy: "http://p:1", noProxy: "10.0.0.0/8, .corp"}
	for h, direct := range map[string]bool{"10.1.2.3": true, "x.corp": true, "hf.co": false} {
		if u, err := c.upstream(h, true); err != nil || (u == nil) != direct {
			t.Errorf("%s：%v %v", h, u, err)
		}
	}
}

func TestPullTrack(t *testing.T) {
	p := newPullTrack()
	at := time.Now()
	add := func(id, status string, cur, total int64) pullState { return p.add(at, id, status, cur, total) }
	add("", "Pulling from x", 0, 0)
	add("a", "Pulling fs layer", 0, 0)
	add("b", "Pulling fs layer", 0, 0)
	add("a", "Waiting", 0, 0)
	if s := add("b", "Waiting", 0, 0); !s.queued || !strings.Contains(s.String(), "排队") {
		t.Errorf("各层都在等时应显示排队：%+v", s)
	}
	at = at.Add(2 * pullStall)
	if p.stalled(at) {
		t.Error("排队不能算没有进展")
	}
	if s := add("a", "Downloading", 1<<30, 4<<30); s.queued || s.String() != "1.0 GiB / 4.0 GiB" {
		t.Errorf("开始下载后：%+v %s", s, s)
	}
	if p.stalled(at.Add(pullStall - time.Second)) {
		t.Error("还没到时间")
	}
	at = at.Add(pullStall)
	add("a", "Downloading", 1<<30, 4<<30) // 有消息但字节数没变
	if !p.stalled(at) {
		t.Error("下载停住了应放弃，哪怕其他层在排队")
	}
}

func TestDiagnoseSharedCard(t *testing.T) {
	m := &member{a: &Agent{st: &store{}}}
	if err := m.a.useRules(nil); err != nil {
		t.Fatal(err)
	}
	f := func() *failure {
		return &failure{source: catalog.SourceContainer, lines: []string{"torch.OutOfMemoryError: CUDA out of memory"}}
	}
	if d := m.diagnose(f()); d.Suggestion.DevicesFactor != 2 {
		t.Errorf("整卡部署应建议加卡：%+v", d.Suggestion)
	}
	m.spec.Resources.MemoryBudget = "8Gi"
	if d := m.diagnose(f()); d.Suggestion.DevicesFactor != 0 || !strings.Contains(d.Advice, "调大显存预算（现在是 8Gi）") {
		t.Errorf("共享卡的部署应建议调大预算：%s %+v", d.Advice, d.Suggestion)
	}
}

// 清单里带来的诊断规则比自带的新才用；读不懂时退回自带的。
func TestManifestRules(t *testing.T) { // 2-J1
	built, err := catalog.Released()
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	const mine = "kind: DiagnosisRules\nrules:\n  - code: mine\n    title: 我的规则\n    advice: 看日志\n    sources: [container]\n    patterns: ['boom']\n"
	for name, c := range map[string]struct {
		at    int64
		rules []string
		code  string
		bad   bool
	}{
		"没有带":  {at: 0, code: "unknown"},
		"带来的新": {at: built.Unix() + 1, rules: []string{mine}, code: "mine"},
		"带来的旧": {at: built.Unix() - 1, rules: []string{mine}, code: "unknown"},
		"读不懂":  {at: built.Unix() + 1, rules: []string{mine, "kind: DiagnosisRules\nnew: 1\n"}, code: "unknown", bad: true},
	} {
		if err := a.useRules(&pb.Manifest{DiagnosisReleased: c.at, Diagnosis: c.rules}); (err != nil) != c.bad {
			t.Errorf("%s：%v", name, err)
		}
		if d := catalog.Diagnose(*a.rules.Load(), catalog.SourceContainer, "", []string{"boom"}); d.Code != c.code {
			t.Errorf("%s：诊断成了 %s，应为 %s", name, d.Code, c.code)
		}
	}
}

func TestFirewallText(t *testing.T) {
	r := fwRules{
		{ports: portRange{20000, 21999}, allowed: parseSources([]string{"10.0.0.0/8", "192.168.1.5"})},
		{ports: portRange{22000, 24999}},
	}
	if got, want := r.String(), "20000-21999 只允许 本机、10.0.0.0/8、192.168.1.5/32；22000-24999 只允许 本机"; got != want {
		t.Errorf("得到 %s\n期望 %s", got, want)
	}
}

func TestParseSources(t *testing.T) {
	got := fmt.Sprint(parseSources([]string{"10.0.0.0/8", "10.1.1.1", "::ffff:1.2.3.4", "bad", "1.2.3.4", "fd00::1"}))
	if got != "[1.2.3.4/32 10.0.0.0/8 fd00::1/128]" {
		t.Error(got)
	}
}

func TestStall(t *testing.T) {
	var w stallWatch
	at := time.Unix(1000, 0)
	step := func(sec int, ok bool, running, tokens float64) time.Duration {
		return w.observe(at.Add(time.Duration(sec)*time.Second), ok, running, tokens)
	}
	step(0, true, 0, 5)
	if d := step(100, true, 0, 5); d != 0 {
		t.Errorf("空闲不算卡死：%s", d)
	}
	if d := step(200, true, 1, 5); d != 0 {
		t.Errorf("请求刚开始不算卡死：%s", d)
	}
	if d := step(230, true, 1, 5); d != 30*time.Second {
		t.Errorf("得到 %s", d)
	}
	if d := step(260, false, 0, 0); d != time.Minute {
		t.Errorf("指标抓不到时应当继续计时：%s", d)
	}
	if d := step(270, true, 1, 6); d != 0 {
		t.Errorf("有新的 token 就恢复：%s", d)
	}
}

func parse(t *testing.T, s string) map[string]*dto.MetricFamily {
	t.Helper()
	p := expfmt.NewTextParser(model.UTF8Validation)
	f, err := p.TextToMetricFamilies(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestEngineValues(t *testing.T) {
	text := func(a, b, c int) string {
		return fmt.Sprintf("# TYPE e:run gauge\ne:run{x=\"1\"} 2\ne:run{x=\"2\"} 3\n# TYPE e:kv gauge\ne:kv{x=\"1\"} 0.2\ne:kv{x=\"2\"} 0.7\n# TYPE e:ttft histogram\ne:ttft_bucket{le=\"0.1\"} %d\ne:ttft_bucket{le=\"1\"} %d\ne:ttft_bucket{le=\"+Inf\"} %d\ne:ttft_sum 1\ne:ttft_count %d\n", a, b, c, c)
	}
	names := map[string]string{"running": "e:run", "kv_usage": "e:kv", "ttft_seconds": "e:ttft", "waiting": "e:missing"}
	tr := &ttftTracker{}
	v := engineValues(parse(t, text(10, 10, 10)), names, tr)
	if !reflect.DeepEqual(v, map[string]float64{"running": 5, "kv_usage": 0.7}) {
		t.Errorf("第一次：%v", v)
	}
	v = engineValues(parse(t, text(10, 110, 110)), names, tr)
	if p := v["ttft_p50"]; p < 0.54 || p > 0.56 {
		t.Errorf("分位数应当只看增量：%v", v)
	}
	if v = engineValues(parse(t, text(0, 1, 1)), names, tr); v["ttft_p50"] != 0 {
		t.Errorf("引擎重启后不应得到分位数：%v", v)
	}
}

func TestMetricsRing(t *testing.T) {
	var s metricsState
	for i := range 800 {
		s.add(&pb.MetricsSample{UnixMs: int64(i+1) * 5000}, nil)
	}
	if len(s.ring) != ringSize {
		t.Fatalf("应当只保留一小时：%d", len(s.ring))
	}
	n := 0
	for xs := s.take(60); len(xs) > 0; xs = s.take(60) {
		n += len(xs)
	}
	if n != ringSize {
		t.Errorf("补发了 %d 条", n)
	}
	s.rewind()
	if xs := s.take(60); len(xs) != 3 {
		t.Errorf("重连后应当重发最后 15 秒：%d", len(xs))
	}
}

func TestMergeDevices(t *testing.T) {
	inv := &plugin.Inventory{Vendor: "x", Devices: []plugin.Device{{UUID: "a", Index: 0}, {UUID: "b", Index: 1}}}
	h := &plugin.Health{Devices: []plugin.DeviceHealth{{UUID: "a", Health: api.DeviceHealthy}}}
	got := mergeDevices([]api.Device{{Uuid: "a"}, {Uuid: "gone", Index: 2, Health: api.DeviceHealthy}}, inv, h)
	if len(got) != 3 || got[0].Health != api.DeviceHealthy || !got[1].Missing || got[2].Uuid != "gone" || !got[2].Missing || got[2].Health != api.DeviceFaulty {
		t.Errorf("%+v", got)
	}
}

func TestImageCandidates(t *testing.T) {
	now := time.Now()
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	got := imageCandidates(map[string]imageRecord{
		"old": {LastUsed: ago(9), Pulled: true}, "derived": {LastUsed: ago(5), Derived: true}, "user": {LastUsed: ago(99)},
		"keep": {LastUsed: ago(99), Pulled: true}, "new": {LastUsed: now, Pulled: true},
	}, map[string]bool{"keep": true}, now)
	if !slices.Equal(got, []string{"old", "derived"}) {
		t.Errorf("%v", got)
	}
}

func TestNeedRenew(t *testing.T) {
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	csr, _, err := pki.NewCSR("n1")
	if err != nil {
		t.Fatal(err)
	}
	crt, _, err := ca.SignNode(csr, "n1")
	if err != nil {
		t.Fatal(err)
	}
	day := 24 * time.Hour
	if needRenew(string(crt), time.Now()) || needRenew(string(crt), time.Now().Add(200*day)) || !needRenew(string(crt), time.Now().Add(300*day)) {
		t.Error("应当在剩余三分之一有效期时续期")
	}
}

func TestStore(t *testing.T) {
	d := dirs{t.TempDir()}
	if err := d.init(); err != nil {
		t.Fatal(err)
	}
	s, err := openStore(d)
	if err != nil {
		t.Fatal(err)
	}
	k := memberKey{"r1", 0}
	if err := s.updateMember(k, func(m *memberState) { m.EngineKey, m.Port, m.DistPort = "ek-secret", 20001, 25016 }); err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(d.root, func(p string, e os.DirEntry, _ error) error {
		if i, err := e.Info(); err == nil && i.Mode().IsRegular() && i.Mode().Perm() != 0o600 {
			t.Errorf("%s 的权限是 %v", p, i.Mode().Perm())
		}
		return nil
	})
	s, err = openStore(d)
	if err != nil {
		t.Fatal(err)
	}
	if u := s.ports(memberKey{"r2", 0}); !u[20001] || !u[25016] {
		t.Errorf("重启后丢了端口登记：%v", u)
	}
	if u := s.ports(k); u[20001] {
		t.Error("自己的端口不应算被占用")
	}
	if got := s.redactKeys("--api-key=ek-secret"); strings.Contains(got, "ek-secret") {
		t.Error(got)
	}
}

func TestServerAddr(t *testing.T) {
	if hp, _, err := serverAddr("https://a.example"); err != nil || hp != "a.example:443" {
		t.Error(hp, err)
	}
	for _, s := range []string{"http://a", "a:8080", ""} {
		if _, _, err := serverAddr(s); err == nil {
			t.Errorf("%q 应当不合法", s)
		}
	}
}
