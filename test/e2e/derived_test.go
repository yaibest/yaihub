// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// TestE2EDerivedImage 用真实的 Docker 构建派生镜像：装上固定版本的依赖，第二个副本复用缓存；装不上时归类为构建失败。
func TestE2EDerivedImage(t *testing.T) {
	const image = "ghcr.io/yaibest/yaihub-fake-engine-python:dev"
	c := exec.Command("docker", "build", "-q", "-t", image, "-")
	c.Stdin = strings.NewReader("FROM python:3.12-slim-bookworm\nCOPY --from=" + env("ENGINE_IMAGE", "ghcr.io/yaibest/yaihub-fake-engine:dev") + " /fake-engine /fake-engine\nENTRYPOINT [\"/fake-engine\"]\n")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := exec.Command("sh", "-c", "docker save "+image+" | docker exec -i "+project+"-node1-1 docker load -q").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, err := os.ReadFile("../fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	y := strings.NewReplacer("name: v1\n", "name: python\n", "image: ghcr.io/yaibest/yaihub-fake-engine:dev", "image: "+image).Replace(string(b))
	ok(t, "POST", "/engines/fake/versions", api.EngineVersionInput{Yaml: y}, nil)
	ok(t, "POST", "/nodes/node2/actions", api.NodeAction{Action: "cordon"}, nil) // 镜像只装进了 node1
	defer ok(t, "POST", "/nodes/node2/actions", api.NodeAction{Action: "uncordon"}, nil)

	bad := &app{t: t, name: "nopip"}
	t.Cleanup(bad.remove)
	ok(t, "POST", "/apply", api.ApplyInput{Yaml: bad.yaml(1, 1, `extras: { pip: ["six==1.17.0"] }`)}, nil) // 基础镜像里没有 pip
	eventually(t, 60*time.Second, "归类为构建失败", func() bool {
		return slices.ContainsFunc(bad.replicas(), func(r api.Replica) bool { return r.Diagnosis.Code == "build_failed" })
	})

	a := &app{t: t, name: "derived"}
	t.Cleanup(a.remove)
	ok(t, "POST", "/apply", api.ApplyInput{Yaml: strings.Replace(a.yaml(1, 1, `extras: { pip: ["six==1.17.0"] }`), "engineVersion: v1", "engineVersion: python", 1)}, nil)
	a.running(110 * time.Second)
	id := containers(t, "node1", a.name)[0]
	if out := sh(t, "node1", "docker exec "+id[:12]+" python3 -c 'import six; print(six.__version__)'"); !strings.Contains(out, "1.17.0") {
		t.Fatalf("容器里没有装上依赖：%s", out)
	}
	built := sh(t, "node1", "docker images -q --filter label=yaihub.kind=derived")
	d := a.get()
	ok(t, "POST", "/deployments/"+a.name+"/actions", api.DeploymentAction{Action: "scale", Replicas: 2}, nil)
	a.running(60 * time.Second)
	if again := sh(t, "node1", "docker images -q --filter label=yaihub.kind=derived"); again != built || strings.TrimSpace(built) == "" {
		t.Fatalf("应该复用已构建的镜像：%q → %q", built, again)
	}
	var p api.DeploymentPreview
	ok(t, "POST", "/deployments/preview", api.DeploymentInput{Name: a.name, Version: d.Version, Spec: d.Spec}, &p)
	if !strings.Contains(p.Dockerfile, "six==1.17.0") {
		t.Fatalf("等价命令里看不到派生镜像的内容：%+v", p)
	}
}
