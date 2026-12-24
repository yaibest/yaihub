// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/system"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// 内核和 Docker 版本不够、Docker 连不上时，接入前检查要指出来。其余各项在 dind 里逐个造故障（TestIntegrationCheck）。
func TestPreflightVersions(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "plugin")
	if b, err := exec.Command("go", "build", "-o", bin, "github.com/yaibest/yaihub/test/fake-device-plugin").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	good := system.Info{OSType: "linux", OperatingSystem: "Ubuntu 24.04", KernelVersion: "6.8.0-45-generic", ServerVersion: "29.1.0"}
	info := good
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		if strings.HasSuffix(r.URL.Path, "/info") {
			_ = json.NewEncoder(w).Encode(info)
		}
	}))
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	a, err := New(Options{DataDir: t.TempDir(), Plugin: bin, NoFirewall: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	check := func(name string) api.CheckResult {
		t.Helper()
		for _, c := range a.Preflight(t.Context()) {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("没有检查 %s", name)
		return api.CheckResult{}
	}
	if !check("操作系统与内核").Ok || !check("Docker").Ok {
		t.Error("版本足够时应当通过")
	}
	info.KernelVersion = "4.18.0-553.el8.x86_64"
	if c := check("操作系统与内核"); c.Ok || c.Fix == "" || !strings.Contains(c.Message, "4.18") {
		t.Errorf("内核太旧：%+v", c)
	}
	info = good
	info.ServerVersion = "24.0.9"
	if c := check("Docker"); c.Ok || c.Fix == "" || !strings.Contains(c.Message, "24.0.9") {
		t.Errorf("Docker 太旧：%+v", c)
	}
	srv.Close()
	if c := check("Docker"); c.Ok || !strings.Contains(c.Fix, "docker.sock") {
		t.Errorf("Docker 连不上：%+v", c)
	}
}

func TestClockCheck(t *testing.T) {
	for d, ok := range map[time.Duration]bool{0: true, 2 * time.Second: true, -2 * time.Second: true, 3 * time.Second: false, -3 * time.Second: false} {
		if c := clockCheck(d); c.Ok != ok || (c.Fix == "") != ok {
			t.Errorf("相差 %s：%+v", d, c)
		}
	}
}

// 主循环卡死时退出进程；正常时不退出。
func TestWatchdog(t *testing.T) {
	a := &Agent{}
	run := func(beat bool) (code int) {
		ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
		defer cancel()
		a.beat.Store(time.Now().UnixNano())
		if beat {
			go func() {
				for ctx.Err() == nil {
					a.beat.Store(time.Now().UnixNano())
					time.Sleep(10 * time.Millisecond)
				}
			}()
		}
		a.watchdog(ctx, 20*time.Millisecond, 200*time.Millisecond, func(c int) { code = c })
		return code
	}
	if c := run(true); c != 0 {
		t.Errorf("主循环正常时退出了：%d", c)
	}
	if c := run(false); c != 70 {
		t.Errorf("主循环卡死时没有退出：%d", c)
	}
}

// 下载器占用内存超过上限、长时间没有进展时都会被终止，并说明原因。内存一项只能在 Linux 上测。
func TestHelperLimits(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "big.sh"), "x=$(head -c 200000000 /dev/zero | tr '\\0' a)\nsleep 60\n")
	write(t, filepath.Join(dir, "idle.sh"), "sleep 60\n")
	px, err := newProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer px.close()
	h := &helpers{python: "/bin/sh", dir: dir, proxy: px, xetCache: t.TempDir(), caFile: func() string { return "" }, maxMemory: 100 << 20}
	run := func(script string, stall time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		return h.run(ctx, script, helperTask{}, nil, stall, func(helperMsg) error { return nil })
	}
	if err := run("idle.sh", time.Second); err == nil || !strings.Contains(err.Error(), "没有任何进展") {
		t.Errorf("没有进展：%v", err)
	}
	if runtime.GOOS != "linux" {
		return
	}
	if err := run("big.sh", 0); err == nil || !strings.Contains(err.Error(), "超过上限") {
		t.Errorf("内存超限：%v", err)
	}
}

func TestLinkState(t *testing.T) {
	dir := t.TempDir()
	for name, s := range map[string]string{"active": "4: ACTIVE", "down": "1: DOWN", "init": "2: INIT"} {
		write(t, filepath.Join(dir, name, "ports/1/state"), s+"\n")
	}
	write(t, filepath.Join(dir, "eth0/operstate"), "up\n")
	write(t, filepath.Join(dir, "eth1/operstate"), "down\n")
	write(t, filepath.Join(dir, "eth2/operstate"), "unknown\n")
	for _, c := range []struct {
		rdma, nic string
		want      api.NicLink
	}{{"active", "", api.LinkUp}, {"down", "eth0", api.LinkDown}, {"init", "", api.LinkDown}, {"", "eth0", api.LinkUp}, {"", "eth1", api.LinkDown}, {"", "eth2", ""}, {"none", "", ""}} {
		p := func(s string) string {
			if s == "" {
				return ""
			}
			return filepath.Join(dir, s)
		}
		if got := linkState(p(c.rdma), p(c.nic)); got != c.want {
			t.Errorf("%q %q：%q", c.rdma, c.nic, got)
		}
	}
}

// 离线导入的模型放在共享目录时，别的节点直接使用，不复制，也从不删除。
func TestImportedInSharedDir(t *testing.T) {
	m, _ := testModels(t)
	ref := api.ModelRef{Source: api.SourceImported, Id: "a/shared", Revision: "v1"}
	id, share := "", t.TempDir()
	{
		src := t.TempDir()
		write(t, filepath.Join(src, "config.json"), "{}")
		id = wire.ModelID(ref)
		if err := importDir(t.Context(), src, share, id, ref, func(int64, int64) {}); err != nil {
			t.Fatal(err)
		}
	}
	a := &Agent{d: dirs{t.TempDir()}, host: &hostFS{}}
	m.shared = a.sharedModel
	m.configure(&pb.Manifest{}, api.EnvSettings{})
	none := func(int64, int64, string) {}
	if _, err := m.acquire(t.Context(), id, ref, none); err == nil || !strings.Contains(err.Error(), "共享目录") {
		t.Fatalf("没有设置共享目录时应当说明：%v", err)
	}
	m.configure(&pb.Manifest{}, api.EnvSettings{SharedDirs: []string{share}})
	dir, err := m.acquire(t.Context(), id, ref, none)
	if err != nil || !strings.HasPrefix(dir, share) {
		t.Fatalf("%q %v", dir, err)
	}
	m.release(id)
	m.clean(t.Context(), func(int64, int64) bool { return false })
	_ = m.remove(t.Context(), id, true)
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		t.Errorf("共享目录里的文件被删了：%v", err)
	}
}

// docker.io 直连不通时改查 Docker 的镜像站：跳过不通的和不是仓库的，不把地址里的密码带出来。
func TestFirstMirror(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	host := strings.TrimPrefix(registry.URL, "http://")
	for _, c := range []struct {
		mirrors []string
		want    string
	}{{nil, ""}, {[]string{"http://127.0.0.1:1/", other.URL}, ""}, {[]string{"http://127.0.0.1:1/", other.URL + "/", "http://u:secret@" + host + "/"}, host}} {
		if got := firstMirror(t.Context(), http.DefaultClient, c.mirrors); got != c.want {
			t.Errorf("%v → %q，应为 %q", c.mirrors, got, c.want)
		}
	}
}
