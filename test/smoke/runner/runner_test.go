// SPDX-License-Identifier: Apache-2.0

package runner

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
// 不放行时，后面的步骤一个都不能跑，写了 if: always() 的也一样。
func TestRunnerAllows(t *testing.T) { // 2-K8
	good := map[string]string{
		"GITHUB_REPOSITORY": "yaibest/yaihub", "GITHUB_REF": "refs/heads/main", "GITHUB_EVENT_NAME": "schedule",
		"GITHUB_WORKFLOW_REF": "yaibest/yaihub/.github/workflows/nightly.yml@refs/heads/main",
	}
	dir := t.TempDir()
	worker, log, next := filepath.Join(dir, "Runner.Worker"), filepath.Join(dir, "refused.log"), filepath.Join(dir, "next")
	if err := os.Symlink("/bin/bash", worker); err != nil { // 假的工作进程，名字和真的一样
		t.Fatal(err)
	}
	// 像真的那样：先运行检查，不管成不成都接着跑下一步。中间再隔一层进程。
	try := func(change map[string]string) (ran bool) {
		_ = os.Remove(next)
		vars := maps.Clone(good)
		maps.Copy(vars, change)
		c := exec.Command(worker, "-c", "sh -c './allow.sh; exit $?'; echo $? > "+next)
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "YAIHUB_RUNNER_LOG=" + log}
		for k, v := range vars {
			c.Env = append(c.Env, k+"="+v)
		}
		out, err := c.CombinedOutput()
		b, no := os.ReadFile(next)
		if no == nil && (err != nil || string(b) != "0\n") {
			t.Errorf("检查没过，后面的步骤还是跑了：%s %s", b, out)
		}
		return no == nil
	}
	for _, event := range []string{"schedule", "workflow_dispatch"} {
		if !try(map[string]string{"GITHUB_EVENT_NAME": event}) {
			t.Errorf("%s 应该放行", event)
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
		if try(change) {
			t.Errorf("%s 不该放行", name)
		}
	}
	if b, _ := os.ReadFile(log); strings.Count(string(b), "不放行") != 10 {
		t.Errorf("要留下记录：%s", b)
	}
}

// 用到真机的只有 nightly.yml，它只定时和手动运行。改了别的工作流去用真机，这里会失败。
func TestWorkflowsKeepOffRealMachine(t *testing.T) { // 2-K8
	files, err := filepath.Glob("../../../.github/workflows/*.yml")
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
