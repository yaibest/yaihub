// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/store"
)

const commTestTimeout = 20 * time.Minute

// startCommTest 在几台节点之间测试多卡通信。first 执行测试，结果写进每台节点的验收基线。
func (s *Server) startCommTest(ctx context.Context, first string, others []string) error {
	names := append([]string{first}, others...)
	slices.Sort(others)
	if len(others) == 0 || len(slices.Compact(others)) != len(names)-1 || slices.Contains(others, first) {
		return invalid("请再选至少一台节点，并且不要重复")
	}
	set := s.globalSettings()
	var nodes []launch.CommTestNode
	from, to := 0, 1<<16
	for _, name := range names {
		n, err := s.node(ctx, s.db, name)
		if err != nil {
			return err
		}
		v, err := s.nodeView(ctx, name)
		if err != nil {
			return err
		}
		if !v.Drained && v.State != api.NodeMaintenance {
			return conflict("测试会占用加速卡，请先排空节点 %s", name)
		}
		a, b := distRange(&set.Env, n)
		from, to = max(from, a), min(to, b)
		t := launch.CommTestNode{Address: v.DataAddress}
		for _, d := range v.Devices {
			if d.Health != api.DeviceFaulty && !d.Missing && d.MigParent == "" && !d.MigEnabled {
				t.Devices = append(t.Devices, d.Uuid)
			}
		}
		nodes = append(nodes, t)
	}
	if from > to {
		return conflict("这些节点的分布式端口区间没有重叠，请检查环境配置里的 distPorts")
	}
	args, err := launch.PlanCommTest(nodes, from)
	if err != nil {
		return conflict("%v", err)
	}
	const title = "多机通信测试"
	for i, name := range names {
		if err := s.markBusy(ctx, name, title); err != nil {
			_, _ = s.db.Exec(ctx, `UPDATE nodes SET busy='' WHERE name=ANY($1)`, names[:i])
			return err
		}
	}
	bg := context.WithoutCancel(ctx)
	go func() {
		err := s.runCommTest(bg, names, args)
		for _, name := range names {
			_ = s.finishNodeJob(bg, name, title, func(context.Context, string) error { return err })
		}
	}()
	return nil
}

func (s *Server) runCommTest(ctx context.Context, names []string, args []launch.CommTestArgs) error {
	var checks []api.CheckResult
	g, gc := errgroup.WithContext(ctx)
	for i, name := range names {
		g.Go(func() error {
			r, err := s.nodes.call(gc, name, launch.CmdCommTest, args[i], commTestTimeout, nil)
			if err != nil {
				return fmt.Errorf("%s：%w", name, err)
			}
			if i == 0 {
				return json.Unmarshal(r.DataJson, &checks)
			}
			return nil
		})
	}
	runErr := g.Wait()
	if len(checks) == 0 {
		c := api.CheckResult{Name: launch.CommTestName, Message: "没有得到结果"}
		if runErr != nil {
			c.Message = runErr.Error()
		}
		checks = append(checks, c)
	}
	// 每台节点的基线里，“对象”都写成这次测试的全部节点。
	for i := range checks {
		checks[i].Target = strings.Join(names, "、")
	}
	if _, err := s.db.Exec(ctx, `UPDATE nodes SET acceptance_at=now(), acceptance=(SELECT coalesce(jsonb_agg(c), '[]') FROM jsonb_array_elements(coalesce(acceptance, '[]')) c WHERE c->>'name'<>$2) || $3::jsonb WHERE name=ANY($1)`,
		names, launch.CommTestName, store.JSON(checks)); err != nil {
		return err
	}
	if runErr != nil {
		return runErr
	}
	for _, c := range checks {
		if !c.Ok {
			return errors.New(c.Message)
		}
	}
	return nil
}
