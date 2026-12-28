// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	tuneGain    = 5                // 比现在的配置好这么多百分比才推荐换
	tuneWait    = 3 * time.Minute  // 临时部署等不到卡，就不再等
	tuneCleanup = 10 * time.Minute // 临时部署删掉后，等它让出卡
)

// tuneRun 是一次正在进行的调优。
type tuneRun struct {
	of     string // 给哪个部署调优
	cancel context.CancelCauseFunc
	base   api.DeploymentSpec
	mu     sync.Mutex
	doc    api.Tuning
}

// tuneManager 记录正在进行的调优。结果写库；控制面重启后没做完的标为失败，并清掉临时部署。
type tuneManager struct {
	mu   sync.Mutex
	runs map[string]*tuneRun
	tick time.Duration // 查看临时部署和压测的间隔
}

type tuneRow struct {
	ID      string     `db:"id"`
	Project string     `db:"project"`
	State   string     `db:"state"`
	Doc     api.Tuning `db:"doc"`
}

func (r *tuneRow) view() api.Tuning {
	v := r.Doc
	v.Project = r.Project
	return v
}

// 调优所属的项目跟着部署走，部署删除后用当时的项目。
const tuneProject = `coalesce((SELECT project FROM deployments WHERE name=t.deployment), t.project)`

const tuneQuery = `SELECT id, ` + tuneProject + ` AS project, state, doc FROM tunings t `

// ---------- 接口 ----------

// ListTunings 列出调优，新的在前。
func (s *Server) ListTunings(w http.ResponseWriter, r *http.Request, p api.ListTuningsParams) {
	rows, err := store.Many[tuneRow](r.Context(), s.db, tuneQuery+`WHERE ($1='' OR deployment=$1) AND ($2::text[] IS NULL OR `+tuneProject+`=ANY($2)) ORDER BY created_at DESC LIMIT 200`, p.Deployment, scopeOf(r.Context()))
	out := make([]api.Tuning, len(rows))
	for i := range rows {
		out[i] = rows[i].view()
	}
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) tuning(ctx context.Context, id string) (api.Tuning, error) {
	row, err := store.One[tuneRow](ctx, s.db, tuneQuery+`WHERE id=$1`, id)
	return row.view(), orNotFound(err, "调优", id)
}

// GetTuning 返回一次调优的进度和结果。
func (s *Server) GetTuning(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	out, err := s.tuning(r.Context(), id)
	reply(w, r, http.StatusOK, out, err)
}

// DeleteTuning 删除已结束的调优。
func (s *Server) DeleteTuning(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	noContent(w, r, func() error {
		tag, err := s.db.Exec(r.Context(), `DELETE FROM tunings WHERE id=$1 AND state IN ('succeeded','failed','cancelled')`, id)
		if err != nil || tag.RowsAffected() > 0 {
			return err
		}
		if _, err := s.tuning(r.Context(), id); err != nil {
			return err
		}
		return conflict("调优还在进行，请先取消")
	}())
}

// CancelTuning 停止调优。临时部署在后台清掉。
func (s *Server) CancelTuning(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	out, err := func() (api.Tuning, error) {
		s.tune.mu.Lock()
		run := s.tune.runs[id]
		s.tune.mu.Unlock()
		if run == nil {
			t, err := s.tuning(r.Context(), id)
			if err == nil {
				err = conflict("调优已经结束")
			}
			return t, err
		}
		run.cancel(errBenchCancelled)
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if t, err := s.tuning(r.Context(), id); err != nil || t.State == api.BenchCancelled {
				return t, err
			}
		}
		return s.tuning(r.Context(), id)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// ApplyTuning 把其中一组参数用到部署上。调优之后部署又改过的，不能直接用。
func (s *Server) ApplyTuning(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	out, err := func() (api.Deployment, error) {
		var none api.Deployment
		var in api.TuningApply
		if err := readJSON(w, r, &in); err != nil {
			return none, err
		}
		ctx := r.Context()
		t, err := s.tuning(ctx, id)
		if err != nil {
			return none, err
		}
		if in.Index < 0 || in.Index >= len(t.Candidates) || t.Candidates[in.Index].State != api.TuneDone {
			return none, invalid("这一组没有测出结果，不能使用")
		}
		d, rev, err := currentRevision(ctx, s.db, t.Deployment)
		if err != nil {
			return none, err
		}
		if d.Revision != t.Revision {
			return none, conflict("部署 %s 在调优之后又改过（调优时是修订 %d，现在是修订 %d），结果不一定还对。请重新调优，或把参数填到部署里", d.Name, t.Revision, d.Revision)
		}
		sp := rev.Input
		sp.Args = t.Candidates[in.Index].Args
		return s.putDeployment(ctx, api.DeploymentInput{Name: d.Name, Version: d.Version, Spec: sp, ConfirmShared: true}, false)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// CreateTuning 校验后开始调优；dryRun 时只给出计划。
func (s *Server) CreateTuning(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.Tuning, error) {
		var in api.TuningInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Tuning{}, err
		}
		return s.createTuning(r.Context(), in)
	}()
	reply(w, r, http.StatusCreated, out, err)
}

func (s *Server) createTuning(ctx context.Context, in api.TuningInput) (api.Tuning, error) {
	var none api.Tuning
	w, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return none, err
	}
	d := w.deployment(in.Deployment)
	if d == nil || d.Deleting || !sees(ctx, d.Project) {
		return none, notFound("部署", in.Deployment)
	}
	rev := d.Revisions[d.Revision]
	if len(rev.Engine.Params) == 0 {
		return none, invalid("引擎版本 %s %s 没有声明 params，不知道哪些参数能调。可以用压测手动对比", rev.Engine.Engine, rev.Engine.Name)
	}
	t := api.Tuning{Id: wire.ReplicaID(), Project: d.Project, Deployment: d.Name, Revision: d.Revision, State: api.BenchPending, Warnings: []string{}, CreatedBy: actor(ctx), CreatedAt: time.Now()}
	if t.Candidates, err = tuneCandidates(rev, in.Candidates); err != nil {
		return none, err
	}
	in.LevelSeconds, in.MaxConcurrency = cmp.Or(in.LevelSeconds, 30), cmp.Or(in.MaxConcurrency, 512)
	if in.WarmupSeconds == nil {
		n := 15
		in.WarmupSeconds = &n
	}
	b := api.BenchmarkInput{Mode: api.BenchAuto, Load: in.Load, Slo: in.Slo, LevelSeconds: in.LevelSeconds, MaxConcurrency: in.MaxConcurrency, WarmupSeconds: in.WarmupSeconds}
	if err := fillBenchmark(&b, cmp.Or(d.Kind, "chat")); err != nil {
		return none, err
	}
	in.Slo, in.Load, t.Slo = b.Slo, b.Load, b.Slo
	if in.Load.Kind == api.LoadShape {
		return none, invalid("临时部署没有线上流量，调优请用合成负载")
	}
	t.Input = in
	// 每组：启动约 3 分钟，加上预热和大约 9 档。
	t.EstimatedMinutes = (len(t.Candidates)*(180+*in.WarmupSeconds+9*(in.LevelSeconds+5)) + 59) / 60
	if in.LevelSeconds < 30 {
		t.Warnings = append(t.Warnings, "每档不到 30 秒，结果只作参考")
	}

	// 现在就有地方放才开始：不去停线上的副本。
	probe := *rev
	probe.Deployment, probe.Project = d.Name+"-tune", w.Projects[d.Project]
	req, err := NewRequest(&probe)
	if err != nil {
		return none, invalid("%v", err)
	}
	p, wait := Place(w, req)
	if p != nil {
		t.Placement, _ = p.view()
	}
	if req.Budget > 0 {
		t.Warnings = append(t.Warnings, "临时部署和别的副本共享一张卡，同卡有负载时结果会偏低")
	}
	if in.DryRun {
		if p == nil {
			t.Message = "现在不能开始：" + wait
		}
		return t, nil
	}
	if p == nil {
		return none, conflict("没有地方放临时部署：%s。调优不会停线上的副本，请先腾出加速卡", wait)
	}

	t.CreatedAt = time.Now()
	run := &tuneRun{of: t.Deployment, base: rev.Spec, doc: t}
	s.bench.mu.Lock()
	defer s.bench.mu.Unlock()
	if s.bench.ctx == nil || s.bench.ctx.Err() != nil {
		return none, unavailable("主控制面正在切换，请稍后重试")
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO tunings (id, project, deployment, state, doc) VALUES ($1,$2,$3,$4,$5)`, t.Id, t.Project, t.Deployment, t.State, t); err != nil {
		if e := (*pgconn.PgError)(nil); errors.As(err, &e) && e.Code == "23505" {
			return none, conflict("它正在调优，请等它结束或先取消")
		}
		return none, err
	}
	auditOf(ctx).object = depObj(t.Deployment)
	auditOf(ctx).detail = fmt.Sprintf("自动调优，试 %d 组", len(t.Candidates))
	rctx, cancel := context.WithCancelCause(s.bench.ctx)
	run.cancel = cancel
	s.tune.mu.Lock()
	s.tune.runs[t.Id] = run
	s.tune.mu.Unlock()
	s.bench.wg.Go(func() { s.runTuning(rctx, run) })
	return t, nil
}

func tuneCandidates(rev *Revision, in []api.TuningCandidateInput) ([]api.TuningCandidate, error) {
	if len(in) == 0 {
		in = catalog.TuneCandidates(&rev.Engine, rev.Spec.Args)
		if len(in) < 2 {
			return nil, invalid("这个引擎版本的 params 里没有平台会调的参数。请在 candidates 里写明要试的几组")
		}
	} else if len(in[0].Values) > 0 { // 总要和现在的配置比
		in = append([]api.TuningCandidateInput{{Title: "现在的配置"}}, in...)
	}
	if len(in) < 2 || len(in) > catalog.MaxTuning {
		return nil, invalid("除了现在的配置，要试的应有 1 到 %d 组", catalog.MaxTuning-1)
	}
	var out []api.TuningCandidate
	for i, c := range in {
		if utf8.RuneCountInString(c.Title) > 60 {
			return nil, invalid("每一组的标题最多 60 个字")
		}
		for k, v := range c.Values {
			if v == "" || len(v) > 200 || strings.ContainsAny(v, "\r\n") {
				return nil, invalid("第 %d 组里 %s 的值不能为空、换行或超过 200 个字符", i+1, k)
			}
		}
		args, skipped := catalog.SetParams(&rev.Engine, rev.Spec.Args, c.Values)
		if len(skipped) > 0 {
			return nil, invalid("%s 没有第 %d 组里的参数，或不支持这个值：%s", rev.Engine.Engine, i+1, strings.Join(skipped, "、"))
		}
		if j := slices.IndexFunc(out, func(o api.TuningCandidate) bool { return slices.Equal(o.Args, args) }); j >= 0 && i > 0 {
			return nil, invalid("第 %d 组和第 %d 组一样", i+1, j+1)
		}
		title := c.Title
		if title == "" {
			var parts []string
			for _, p := range rev.Engine.Params {
				if v, ok := c.Values[p.Key]; ok {
					parts = append(parts, p.Title+" "+v)
				}
			}
			title = cmp.Or(strings.Join(parts, "，"), "现在的配置")
		}
		out = append(out, api.TuningCandidate{Title: title, Values: nonNilMap(c.Values), Args: nonNil(args), State: api.TunePending})
	}
	return out, nil
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return maps.Clone(m)
}

// ---------- 运行 ----------

// failStaleTunings 收拾前任没做完的调优。
func (s *Server) failStaleTunings(ctx context.Context) error {
	rows, err := store.Many[tuneRow](ctx, s.db, tuneQuery+`WHERE state IN ('pending','preparing','running')`)
	if err != nil {
		return err
	}
	for i := range rows {
		t := &rows[i].Doc
		for j := range t.Candidates {
			c := &t.Candidates[j]
			if c.Deployment != "" { // 名字还在，说明没来得及删
				if err := s.dropTemp(ctx, c.Deployment); err != nil {
					return err
				}
				c.Deployment = ""
			}
			if c.State != api.TuneDone && c.State != api.TuneFailed {
				c.State = api.TuneSkipped
			}
		}
		t.State, t.Message, t.FinishedAt = api.BenchFailed, "控制面重启或切换，调优中断", time.Now()
		if err := s.saveTuning(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) saveTuning(ctx context.Context, t *api.Tuning) error {
	_, err := s.db.Exec(ctx, `UPDATE tunings SET state=$2, doc=$3 WHERE id=$1`, t.Id, t.State, t)
	return err
}

// set 修改进度并写库。
func (s *Server) setTuning(ctx context.Context, r *tuneRun, fn func(t *api.Tuning)) error {
	r.mu.Lock()
	fn(&r.doc)
	doc := r.doc
	doc.Candidates = slices.Clone(doc.Candidates)
	r.mu.Unlock()
	return s.saveTuning(ctx, &doc)
}

func (s *Server) runTuning(ctx context.Context, r *tuneRun) {
	defer r.cancel(nil)
	err := s.doTuning(ctx, r)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		err = cause
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	e := s.setTuning(bg, r, func(t *api.Tuning) {
		t.FinishedAt = time.Now()
		for i := range t.Candidates {
			c := &t.Candidates[i]
			if c.State != api.TuneDone && c.State != api.TuneFailed {
				c.State = api.TuneSkipped
			}
			if c.Deployment != "" {
				if err := s.dropTemp(bg, c.Deployment); err != nil {
					slog.Error("清理调优的临时部署失败", "deployment", c.Deployment, "err", err)
				}
			}
		}
		switch {
		case err == nil:
			t.State = api.BenchSucceeded
			concludeTuning(t)
		case errors.Is(err, errBenchCancelled):
			t.State, t.Message = api.BenchCancelled, "已取消"
		case ctx.Err() != nil:
			t.State, t.Message = api.BenchFailed, "控制面重启或切换，调优中断"
		default:
			t.State, t.Message = api.BenchFailed, err.Error()
		}
	})
	if e != nil {
		slog.Error("保存调优结果失败", "tuning", r.doc.Id, "err", e)
	}
	s.tune.mu.Lock()
	delete(s.tune.runs, r.doc.Id)
	s.tune.mu.Unlock()
	switch r.doc.State {
	case api.BenchSucceeded:
		s.emit(bg, api.LevelGood, depObj(r.doc.Deployment), "TuningDone", "自动调优完成："+r.doc.Message)
	case api.BenchFailed:
		s.emit(bg, api.LevelWarn, depObj(r.doc.Deployment), "TuningFailed", "自动调优失败："+r.doc.Message)
	}
}

func (s *Server) doTuning(ctx context.Context, r *tuneRun) error {
	n := len(r.doc.Candidates)
	for i := range n {
		err := s.setTuning(ctx, r, func(t *api.Tuning) {
			if i == 0 {
				t.StartedAt = time.Now()
			}
			t.State, t.Message = api.BenchRunning, fmt.Sprintf("第 %d 组，共 %d 组：%s", i+1, n, t.Candidates[i].Title)
		})
		if err == nil {
			err = s.tryCandidate(ctx, r, i)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			continue
		}
		// 这一组不行，记下原因，接着试下一组。
		if e := s.setTuning(ctx, r, func(t *api.Tuning) { t.Candidates[i].State, t.Candidates[i].Message = api.TuneFailed, err.Error() }); e != nil {
			return e
		}
		if errors.Is(err, errNoRoom) {
			return err
		}
	}
	return nil
}

var errNoRoom = errors.New("临时部署等不到加速卡，可能被别的部署占用了")

func (s *Server) tryCandidate(ctx context.Context, r *tuneRun, i int) (err error) {
	w, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return err
	}
	base := r.doc.Deployment
	name := w.freeName(fmt.Sprintf("%s-tune-%d", strings.TrimRight(base[:min(len(base), 50)], ".-"), i+1), "")
	sp := r.base
	sp.Args = r.doc.Candidates[i].Args
	none, one, warm := 0, 1, 0
	sp.StandbyCaches = &none
	if err := s.setTuning(ctx, r, func(t *api.Tuning) { t.Candidates[i].State, t.Candidates[i].Deployment = api.TuneStarting, name }); err != nil {
		return err
	}
	began := time.Now()
	if _, err := s.putDeployment(ctx, api.DeploymentInput{Name: name, Project: r.doc.Project, Replicas: &one, WarmStandby: &warm, Spec: sp, ConfirmShared: true}, true); err != nil {
		_ = s.setTuning(ctx, r, func(t *api.Tuning) { t.Candidates[i].Deployment = "" }) // 没建成，别去删同名的
		return err
	}
	defer func() { // 等它让出卡，下一组才放得下
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if e := s.dropTemp(bg, name); e != nil {
			err = errors.Join(err, e)
			return
		}
		_ = s.setTuning(bg, r, func(t *api.Tuning) { t.Candidates[i].Deployment = "" })
		_ = s.poll(ctx, tuneCleanup, func(w *World) (bool, error) { return w.deployment(name) == nil, nil })
	}()
	if err := s.poll(ctx, 0, func(w *World) (bool, error) {
		d := w.deployment(name)
		if d == nil || d.Deleting {
			return false, errors.New("临时部署被删掉了")
		}
		for _, x := range w.byDeployment()[name] {
			dg := x.Diagnosis
			for _, m := range x.Members {
				dg = cmp.Or(dg, m.Diagnosis)
			}
			switch {
			case x.State == api.ReplicaRunning:
				return true, nil
			case dg != nil: // 参数不合适，再试也一样，不等自动重试
				return false, fmt.Errorf("启动失败：%s。%s", dg.Title, strings.Join(dg.Matched[:min(1, len(dg.Matched))], ""))
			case x.State == api.ReplicaFailed:
				return false, fmt.Errorf("启动失败：%s", x.Reason)
			case x.State == api.ReplicaWaiting && time.Since(began) > tuneWait:
				return false, errNoRoom
			}
		}
		return false, nil
	}); err != nil {
		return err
	}
	in := r.doc.Input
	b, err := s.createBenchmark(ctx, api.BenchmarkInput{Deployment: name, Mode: api.BenchAuto, Load: in.Load, Slo: in.Slo, MaxConcurrency: in.MaxConcurrency, LevelSeconds: in.LevelSeconds, WarmupSeconds: in.WarmupSeconds, Confirm: true})
	if err != nil {
		return err
	}
	if err := s.setTuning(ctx, r, func(t *api.Tuning) {
		c := &t.Candidates[i]
		c.State, c.Benchmark, c.StartSeconds = api.TuneMeasuring, b.Id, time.Since(began).Seconds()
	}); err != nil {
		return err
	}
	if err := s.poll(ctx, 0, func(*World) (bool, error) {
		s.bench.mu.Lock()
		run := s.bench.runs[b.Id]
		s.bench.mu.Unlock()
		return run == nil, nil
	}); err != nil {
		s.bench.mu.Lock()
		run := s.bench.runs[b.Id]
		s.bench.mu.Unlock()
		if run != nil {
			run.cancel(errBenchCancelled)
		}
		return err
	}
	if b, err = s.benchmark(ctx, b.Id); err != nil {
		return err
	}
	if b.State != api.BenchSucceeded {
		return fmt.Errorf("压测没有完成：%s", b.Message)
	}
	return s.setTuning(ctx, r, func(t *api.Tuning) {
		c := &t.Candidates[i]
		if b.SafeLevel == nil {
			c.State, c.Message = api.TuneFailed, "并发 1 也达不到目标"
			return
		}
		l := &b.Levels[*b.SafeLevel]
		c.State, c.Capacity, c.TtftP95, c.TpotP95 = api.TuneDone, b.Capacity, l.Ttft.P95, l.Tpot.P95
	})
}

// poll 反复查看，直到 done 为真、出错或超时；limit 为 0 表示不限时。
func (s *Server) poll(ctx context.Context, limit time.Duration, done func(w *World) (bool, error)) error {
	start := time.Now()
	for {
		w, err := s.loadWorld(ctx, s.db)
		if err != nil {
			return err
		}
		if ok, err := done(w); ok || err != nil {
			return err
		}
		if limit > 0 && time.Since(start) > limit {
			return errors.New("等待超时")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cmp.Or(s.tune.tick, time.Second)):
		}
	}
}

// dropTemp 删除调优用的临时部署。
func (s *Server) dropTemp(ctx context.Context, name string) error {
	err := s.locked(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE deployments SET deleting=true, version=version+1, updated_at=now() WHERE name=$1 AND NOT deleting`, name)
		return err
	})
	s.wake()
	return err
}

// concludeTuning 比较各组，推荐达标时吞吐最高的；提升不明显就建议不换。
func concludeTuning(t *api.Tuning) {
	unit := func(c *api.TuningCandidate) float64 { return cmp.Or(c.Capacity.TokenRate, c.Capacity.RequestRate) }
	best, done := -1, 0
	now := &t.Candidates[0]
	for i := range t.Candidates {
		c := &t.Candidates[i]
		if c.State != api.TuneDone {
			continue
		}
		done++
		if now.State == api.TuneDone && i > 0 && unit(now) > 0 {
			g := (unit(c)/unit(now) - 1) * 100
			c.Gain = &g
		}
		if best < 0 || unit(c) > unit(&t.Candidates[best]) {
			best = i
		}
	}
	switch {
	case best < 0:
		t.State, t.Message = api.BenchFailed, "没有一组测出结果，原因见各组的说明"
		return
	case now.State == api.TuneDone && best > 0 && *t.Candidates[best].Gain < tuneGain:
		t.Message = fmt.Sprintf("现在的配置已经够好：最好的一组吞吐只多 %.0f%%", *t.Candidates[best].Gain)
		best = 0
	case best == 0:
		t.Message = "现在的配置就是最好的"
	case now.State != api.TuneDone:
		t.Message = fmt.Sprintf("推荐“%s”。现在的配置没有测出结果，算不出提升", t.Candidates[best].Title)
	default:
		t.Message = fmt.Sprintf("推荐“%s”，吞吐比现在多 %.0f%%", t.Candidates[best].Title, *t.Candidates[best].Gain)
	}
	if done < len(t.Candidates) {
		t.Message += fmt.Sprintf("；有 %d 组没有结果", len(t.Candidates)-done)
	}
	t.Best = &best
}
