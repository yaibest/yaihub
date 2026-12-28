// SPDX-License-Identifier: Apache-2.0

package smoke

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// 外部提交的代码到不了真机：运行器只放行主干上 nightly.yml 的定时和手动运行。
func TestRunnerAllows(t *testing.T) { // 2-K8
	good := map[string]string{
		"GITHUB_REPOSITORY": "yaibest/yaihub", "GITHUB_REF": "refs/heads/main", "GITHUB_EVENT_NAME": "schedule",
		"GITHUB_WORKFLOW_REF": "yaibest/yaihub/.github/workflows/nightly.yml@refs/heads/main",
	}
	try := func(change map[string]string) error {
		vars := maps.Clone(good)
		maps.Copy(vars, change)
		c := exec.Command("./allow.sh")
		c.Env = []string{"PATH=" + os.Getenv("PATH")}
		for k, v := range vars {
			c.Env = append(c.Env, k+"="+v)
		}
		return c.Run()
	}
	for _, event := range []string{"schedule", "workflow_dispatch"} {
		if err := try(map[string]string{"GITHUB_EVENT_NAME": event}); err != nil {
			t.Errorf("%s 应该放行：%v", event, err)
		}
	}
	for name, change := range map[string]map[string]string{
		"别人的拉取请求":    {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_REF": "refs/pull/7/merge", "GITHUB_WORKFLOW_REF": "yaibest/yaihub/.github/workflows/nightly.yml@refs/pull/7/merge"},
		"拉取请求，在主干上跑": {"GITHUB_EVENT_NAME": "pull_request_target"},
		"评论触发的":      {"GITHUB_EVENT_NAME": "issue_comment"},
		"别的工作流触发的":   {"GITHUB_EVENT_NAME": "workflow_run"},
		"推送":         {"GITHUB_EVENT_NAME": "push"},
		"别的分支手动运行":   {"GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/test", "GITHUB_WORKFLOW_REF": "yaibest/yaihub/.github/workflows/nightly.yml@refs/heads/test"},
		"标签":         {"GITHUB_REF": "refs/tags/main"},
		"别的工作流":      {"GITHUB_WORKFLOW_REF": "yaibest/yaihub/.github/workflows/ci.yml@refs/heads/main"},
		"复制出去的仓库":    {"GITHUB_REPOSITORY": "someone/yaihub", "GITHUB_WORKFLOW_REF": "someone/yaihub/.github/workflows/nightly.yml@refs/heads/main"},
		"什么都没有":      {"GITHUB_REPOSITORY": "", "GITHUB_REF": "", "GITHUB_EVENT_NAME": "", "GITHUB_WORKFLOW_REF": ""},
	} {
		if try(change) == nil {
			t.Errorf("%s 不该放行", name)
		}
	}
}

// 用到真机的只有 nightly.yml，它只定时和手动运行。改了别的工作流去用真机，这里会失败。
func TestWorkflowsKeepOffRealMachine(t *testing.T) { // 2-K8
	files, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil || len(files) < 4 {
		t.Fatal(files, err)
	}
	found := false
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w struct {
			On   map[string]any `yaml:"on"`
			Jobs map[string]struct {
				RunsOn any `yaml:"runs-on"`
			}
		}
		if err := yaml.Unmarshal(b, &w); err != nil {
			t.Fatal(f, err)
		}
		for name, j := range w.Jobs {
			s, _ := j.RunsOn.(string)
			if strings.HasPrefix(s, "ubuntu-") || s == "${{ matrix.runner }}" && !strings.Contains(string(b), "self-hosted") {
				continue // GitHub 提供的机器
			}
			found = true
			on := slices.Sorted(maps.Keys(w.On))
			if filepath.Base(f) != "nightly.yml" || !slices.Equal(on, []string{"schedule", "workflow_dispatch"}) {
				t.Errorf("%s 的 %s 会在自己的机器上跑，触发方式是 %v", f, name, on)
			}
		}
	}
	if !found {
		t.Error("没有找到每晚的真机测试")
	}
}
