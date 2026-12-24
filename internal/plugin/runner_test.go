// SPDX-License-Identifier: Apache-2.0

package plugin_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/plugin"
)

func build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/yaibest/yaihub/test/fake-device-plugin").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	return bin
}

func config(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFakePlugin(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "c.json")
	t.Setenv("YAIHUB_PLUGIN_FAKE_CONFIG", cfg)
	config(t, cfg, `{"count":8,"prefix":"n","topology":"switch"}`)
	r := plugin.NewRunner(build(t))
	defer r.Close()
	ctx := context.Background()

	inv, err := r.Inventory(ctx)
	if err != nil || len(inv.Devices) != 8 || len(inv.Links) != 28 {
		t.Fatalf("盘点：%v %+v", err, inv)
	}
	pid := r.PID()

	config(t, cfg, `{"count":4,"prefix":"n","devices":{"0":{"xid":79},"1":{"ecc":2},"2":{"missing":true},"3":{"eccCorrected":500}}}`)
	h, err := r.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]api.DeviceHealth{"GPU-fake-n-0": api.DeviceFaulty, "GPU-fake-n-1": api.DeviceFaulty, "GPU-fake-n-3": api.DeviceDegraded}
	if len(h.Devices) != len(want) {
		t.Fatalf("掉卡仍在列表里：%+v", h)
	}
	for _, d := range h.Devices {
		if d.Health != want[d.UUID] || d.Reason == "" {
			t.Errorf("%+v", d)
		}
	}
	if _, err = r.Allocate(ctx, []string{"GPU-fake-n-2"}, nil); err == nil {
		t.Error("掉线的卡不应能分配")
	}
	var ce *plugin.CallError
	if !errors.As(err, &ce) || r.PID() != pid {
		t.Error("插件自己返回错误时不应重启进程")
	}

	// 卡住：超时后终止并在下次调用时重启。
	r.SetTimeouts(300 * time.Millisecond)
	config(t, cfg, `{"count":1,"hang":["metrics"]}`)
	start := time.Now()
	if _, err := r.Metrics(ctx); !errors.Is(err, plugin.ErrTimeout) {
		t.Fatalf("应超时：%v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("超时没有生效")
	}
	r.SetTimeouts(5 * time.Second)
	if _, err := r.Health(ctx); err != nil || r.PID() == pid {
		t.Fatalf("应重启插件：%v", err)
	}
	config(t, cfg, `{"count":1,"crash":["health"]}`)
	if _, err := r.Health(ctx); err == nil {
		t.Fatal("崩溃应返回错误")
	}
	if m, err := r.Metrics(ctx); err != nil || len(m.Devices) != 1 {
		t.Fatalf("崩溃后应恢复：%v", err)
	}
}
