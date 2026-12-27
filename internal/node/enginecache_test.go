// SPDX-License-Identifier: Apache-2.0

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

func TestEngineCache(t *testing.T) {
	t.Parallel()
	a := testAgent(t)
	ref := api.ModelRef{Source: api.SourceModelScope, Id: "o/m", Revision: "abc"}
	use := func(m *member, project, image string) (string, func()) {
		in := launch.Input{Member: &pb.DesiredMember{Deployment: "d", Project: project}, Image: image}
		release := m.useEngineCache(&in)
		if len(in.CacheMounts) == 0 {
			return "", release
		}
		if x := in.CacheMounts[0]; x.Container != "/root/.cache/x" || !strings.HasPrefix(x.Host, filepath.Join(a.d.engineCache(), wire.ModelID(ref))) {
			t.Errorf("%+v", x)
		}
		return in.CacheMounts[0].Host, release
	}
	newOne := func(r api.ModelRef, dirs ...string) *member {
		return &member{a: a, spec: api.DeploymentSpec{Model: r}, engine: api.EngineVersionSpec{CacheDirs: dirs}}
	}
	m, other := newOne(ref, "/root/.cache/x"), newOne(ref, "/root/.cache/x")

	dir, release := use(m, "p", "i1")
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o777 {
		t.Fatalf("引擎不一定是 root，目录要可写：%v %v", st, err)
	}
	if st, err := os.Stat(a.d.engineCache()); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("主机上的其他用户不能改缓存：%v %v", st, err)
	}
	if d, r := use(other, "p", "i1"); d != "" {
		t.Error("同一份缓存同时只给一个启动中的成员")
	} else {
		r()
	}
	if d, r := use(other, "p", "i1"); d != "" {
		t.Error("没拿到缓存的成员不能把别人的锁放掉")
	} else {
		r()
	}
	write(t, filepath.Join(dir, "a"), "编译结果")
	release()

	d, release := use(other, "p", "i1")
	if b, _ := os.ReadFile(filepath.Join(d, "a")); d != dir || string(b) != "编译结果" {
		t.Error("重启后应当用上次的缓存")
	}
	release()
	for _, x := range [][2]string{{"q", "i1"}, {"p", "i2"}, {"", "i1"}} {
		d, release := use(m, x[0], x[1])
		if d == dir || d == "" {
			t.Errorf("换了项目或镜像 %v 不能共用", x)
		}
		release()
	}

	m.dropCache = true
	d, release = use(m, "p", "i1")
	if _, err := os.Stat(filepath.Join(d, "a")); d != dir || !os.IsNotExist(err) || m.dropCache {
		t.Errorf("启动失败过就清空一次：%v", err)
	}
	release()

	for name, x := range map[string]*member{"引擎没有写缓存目录": newOne(ref), "节点本地的模型": newOne(api.ModelRef{Source: api.SourceLocal, Id: "/data/m"}, "/root/.cache/x")} {
		if d, _ := use(x, "p", "i1"); d != "" {
			t.Errorf("%s：不应当有缓存", name)
		}
	}

	removeEngineCache(a.d.engineCache(), wire.ModelID(ref))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("删除模型时没有一起删除")
	}
}
