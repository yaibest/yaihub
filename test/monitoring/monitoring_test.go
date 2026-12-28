// SPDX-License-Identifier: Apache-2.0

package monitoring

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const dir = "../../deploy/monitoring"

// 看板和规则里的指标，代码里都要有：改了指标名却忘了改看板，在这里失败。
// 语法和告警的行为由 promtool 检查（make monitoring），真的抓不抓得到由端到端测试检查。
func TestMetricsExist(t *testing.T) { // 2-K4
	defined := map[string]bool{"process_resident_memory_bytes": true, "go_goroutines": true} // Prometheus 客户端库自带的
	literal := regexp.MustCompile(`"(yaihub_[a-z_]+)"`)
	for _, root := range []string{"../../internal/gateway", "../../internal/controlplane", "../../internal/node"} {
		if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p)
			for _, m := range literal.FindAllStringSubmatch(string(b), -1) {
				defined[m[1]] = true
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile("../../internal/catalog/engine.go") // 引擎的统一指标，名字是 yaihub_engine_ 加上它
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`Metric\w+\s*=\s*"(\w+)"`).FindAllStringSubmatch(string(b), -1) {
		defined["yaihub_engine_"+m[1]] = true
	}
	qs, err := Queries(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) < 50 {
		t.Fatalf("只读出 %d 条查询", len(qs))
	}
	for _, q := range qs {
		ms := Metrics(q.Expr)
		if len(ms) == 0 && !strings.Contains(q.Expr, "up{") {
			t.Errorf("%s 没有用到指标：%s", q.From, q.Expr)
		}
		for _, m := range ms {
			if !defined[m] && !defined[Base(m)] {
				t.Errorf("%s 用了代码里没有的指标 %s", q.From, m)
			}
		}
	}
}

func TestDashboards(t *testing.T) { // 2-K4
	ds, err := Dashboards(dir)
	if err != nil {
		t.Fatal(err)
	}
	uids := map[string]bool{}
	for _, d := range ds {
		if d.UID == "" || uids[d.UID] {
			t.Errorf("%s 的 uid 为空或重复", d.Title)
		}
		uids[d.UID] = true
		ids := map[int]bool{}
		for _, p := range d.Panels {
			if p.ID == 0 || ids[p.ID] || p.Title == "" {
				t.Errorf("%s：第 %d 块没有标题，或编号重复", d.Title, p.ID)
			}
			ids[p.ID] = true
		}
	}
	if len(ds) != 3 {
		t.Errorf("应该有总览、服务、节点三张，得到 %d 张", len(ds))
	}
}

// 每条规则都写清楚出了什么事、怎么办，并且有测试。
func TestAlertsAreTested(t *testing.T) { // 2-K4
	as, err := Alerts(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "alerts_test.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Annotations["summary"] == "" || a.Annotations["description"] == "" || (a.Labels["severity"] != "warning" && a.Labels["severity"] != "critical") {
			t.Errorf("%s 缺说明或级别", a.Alert)
		}
		if !strings.Contains(string(b), a.Alert) {
			t.Errorf("%s 没有测试", a.Alert)
		}
	}
}
