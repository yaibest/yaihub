// SPDX-License-Identifier: Apache-2.0

// Package monitoring 读出 deploy/monitoring 里的看板和告警规则用了哪些查询和指标，供测试核对。
package monitoring

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Query 是看板或规则里的一条查询。
type Query struct{ From, Expr string }

// Alert 是一条告警规则。
type Alert struct {
	Alert, Expr, For    string
	Labels, Annotations map[string]string
}

// Panel 是看板里的一块。
type Panel struct {
	ID      int
	Title   string
	Type    string
	Targets []struct{ Expr string }
}

// Dashboard 是一张 Grafana 看板。
type Dashboard struct {
	UID, Title string
	Panels     []Panel
}

// Dashboards 读出全部看板。dir 是 deploy/monitoring。
func Dashboards(dir string) ([]Dashboard, error) {
	files, err := filepath.Glob(filepath.Join(dir, "grafana", "*.json"))
	if err != nil {
		return nil, err
	}
	var out []Dashboard
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var d Dashboard
		if err := json.Unmarshal(b, &d); err != nil {
			return nil, fmt.Errorf("%s：%w", f, err)
		}
		out = append(out, d)
	}
	return out, nil
}

// Alerts 读出全部告警规则。
func Alerts(dir string) ([]Alert, error) {
	b, err := os.ReadFile(filepath.Join(dir, "alerts.yaml"))
	if err != nil {
		return nil, err
	}
	var x struct{ Groups []struct{ Rules []Alert } }
	if err := yaml.Unmarshal(b, &x); err != nil {
		return nil, err
	}
	var out []Alert
	for _, g := range x.Groups {
		out = append(out, g.Rules...)
	}
	return out, nil
}

// Queries 列出看板和规则里的全部查询。
func Queries(dir string) ([]Query, error) {
	ds, err := Dashboards(dir)
	if err != nil {
		return nil, err
	}
	as, err := Alerts(dir)
	if err != nil {
		return nil, err
	}
	var out []Query
	for _, d := range ds {
		for _, p := range d.Panels {
			for _, t := range p.Targets {
				out = append(out, Query{d.Title + "/" + p.Title, t.Expr})
			}
		}
	}
	for _, a := range as {
		out = append(out, Query{a.Alert, a.Expr})
	}
	return out, nil
}

var names = regexp.MustCompile(`\b(yaihub|go|process)_[a-z_]+\b`)

// Metrics 是一条查询用到的指标。
func Metrics(expr string) []string {
	out := names.FindAllString(expr, -1)
	slices.Sort(out)
	return slices.Compact(out)
}

// Base 去掉分布类指标的后缀，得到代码里登记的名字。
func Base(metric string) string {
	for _, s := range []string{"_bucket", "_count", "_sum"} {
		metric = strings.TrimSuffix(metric, s)
	}
	return metric
}
