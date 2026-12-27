// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	benchPrepare  = time.Hour       // 拉镜像、下载 tokenizer
	benchOverhead = 5 * time.Minute // 一档之外的时间：启动容器、生成提示词、写结果
	benchDrain    = 2 * time.Minute // 等被测副本上已有的请求结束
	maxLevels     = 32
)

// benchManager 管理正在进行的压测，只在主实例上有内容。
type benchManager struct {
	tools    []bench.Tool
	headroom atomic.Pointer[map[string]*float64]

	mu   sync.Mutex
	ctx  context.Context // 当前任期；不是主实例时为空
	wg   sync.WaitGroup
	runs map[string]*benchRun
}

// benchRun 是一次正在进行的压测。mu 保护 doc 以外的可变字段；doc 只由运行它的协程修改。
type benchRun struct {
	id, secret  string
	services    []string // 临时密钥能调用的服务或部署
	deployments []string // 受影响的部署
	replica     string   // 被摘出转发的副本；压整个服务时为空
	cancel      context.CancelCauseFunc
	rec         *benchRecorder
	signals     []bench.Signals // 和 doc.Levels 一一对应，只由运行它的协程读写

	mu     sync.Mutex
	active bool // 副本已摘出、密钥已生效
	node   string
	nodes  []string // 需要每秒采样的节点
	token  string   // tokenizer 用的访问令牌
	doc    api.Benchmark
}

var errBenchCancelled = errors.New("已取消")

func (b *benchManager) each(fn func(*benchRun) bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.runs {
		r.mu.Lock()
		ok := fn(r)
		r.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// held 判断副本是不是因为压测被摘出了转发。
func (b *benchManager) held(replica string) bool {
	return b.each(func(r *benchRun) bool { return r.active && r.replica != "" && r.replica == replica })
}

// busy 判断副本是不是正在承受压测的负载。
func (b *benchManager) busy(deployment, replica string) bool {
	return b.each(func(r *benchRun) bool {
		return r.active && (r.replica == replica || (r.replica == "" && slices.Contains(r.deployments, deployment)))
	})
}

// keys 是压测用的临时密钥，只放进网关快照，不存数据库。
func (b *benchManager) keys() (out []*pb.GwKey) {
	b.each(func(r *benchRun) bool {
		if r.active {
			out = append(out, &pb.GwKey{Id: "benchmark-" + r.id, Hash: wire.HashKey(r.secret), Services: r.services, Benchmark: true, BenchmarkReplica: r.replica})
		}
		return false
	})
	slices.SortFunc(out, func(a, b *pb.GwKey) int { return cmp.Compare(a.Id, b.Id) })
	return out
}

// onNode 返回节点要不要每秒采样，以及压测需要的凭据。
func (b *benchManager) onNode(node string) (fast bool, secrets []string) {
	b.each(func(r *benchRun) bool {
		fast = fast || slices.Contains(r.nodes, node)
		if r.node == node && r.token != "" {
			secrets = append(secrets, r.token)
		}
		return false
	})
	return fast, secrets
}

// ---------- 接口 ----------

// benchProject 是压测现在所属的项目：跟着部署或服务走，它们删除后用当时的项目。
const benchProject = `coalesce((SELECT project FROM deployments WHERE name=b.deployment), (SELECT project FROM services WHERE name=b.service), b.project)`

type benchRow struct {
	ID       string        `db:"id"`
	Project  string        `db:"project"`
	State    string        `db:"state"`
	Doc      api.Benchmark `db:"doc"`
	Timeline []byte        `db:"timeline"`
}

func (r *benchRow) view() api.Benchmark {
	v := r.Doc
	v.Project = r.Project
	return v
}

// visibleBenchmarks 是当前用户能看到的压测；管理员返回空，表示全部。
func (s *Server) visibleBenchmarks(ctx context.Context) (map[string]bool, error) {
	scope := scopeOf(ctx)
	if scope == nil {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT id FROM benchmarks b WHERE `+benchProject+`=ANY($1)`, scope)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// ListBenchmarks 列出压测记录，不含时间轴。
func (s *Server) ListBenchmarks(w http.ResponseWriter, r *http.Request, p api.ListBenchmarksParams) {
	rows, err := store.Many[benchRow](r.Context(), s.db, `SELECT id, `+benchProject+` AS project, state, doc, '[]'::jsonb AS timeline FROM benchmarks b
		WHERE ($1='' OR deployment=$1) AND ($2='' OR service=$2) AND ($3::text[] IS NULL OR `+benchProject+`=ANY($3)) ORDER BY created_at DESC, id LIMIT $4`,
		p.Deployment, p.Service, scopeOf(r.Context()), limitOf(p.Limit, 50, 500))
	out := make([]api.Benchmark, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].view())
	}
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) benchmark(ctx context.Context, id string) (api.Benchmark, error) {
	row, err := store.One[benchRow](ctx, s.db, `SELECT id, `+benchProject+` AS project, state, doc, timeline FROM benchmarks b WHERE id=$1`, id)
	if err != nil {
		return api.Benchmark{}, orNotFound(err, "压测", id)
	}
	v := row.view()
	if err := json.Unmarshal(row.Timeline, &v.Timeline); err != nil {
		return v, err
	}
	s.bench.mu.Lock()
	run := s.bench.runs[id]
	s.bench.mu.Unlock()
	if run != nil { // 进行中的曲线还在内存里
		run.mu.Lock()
		v.Message = run.doc.Message
		run.mu.Unlock()
		v.Timeline = run.rec.timeline()
	}
	if v.Input.Baseline != "" && v.State == api.BenchSucceeded {
		old, err := store.One[benchRow](ctx, s.db, `SELECT id, project, state, doc, '[]'::jsonb AS timeline FROM benchmarks WHERE id=$1`, v.Input.Baseline)
		if err == nil {
			v.Comparison = compare(&old.Doc, &v)
		} else if !errors.Is(err, store.ErrNotFound) {
			return v, err
		}
	}
	return v, nil
}

// GetBenchmark 返回一次压测的结果和时间轴。
func (s *Server) GetBenchmark(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	out, err := s.benchmark(r.Context(), id)
	reply(w, r, http.StatusOK, out, err)
}

// DeleteBenchmark 删除已结束的压测；它产出的容量档案一起删除。
func (s *Server) DeleteBenchmark(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	noContent(w, r, func() error {
		tag, err := s.db.Exec(r.Context(), `DELETE FROM benchmarks WHERE id=$1 AND state IN ('succeeded','failed','cancelled')`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if _, err := s.benchmark(r.Context(), id); err != nil {
				return err
			}
			return conflict("压测还在进行，请先取消")
		}
		return nil
	}())
}

// CancelBenchmark 停止正在进行的压测，被测副本恢复接收请求。已经压完的档位保留。
func (s *Server) CancelBenchmark(w http.ResponseWriter, r *http.Request, id api.ObjectId) {
	out, err := func() (api.Benchmark, error) {
		s.bench.mu.Lock()
		run := s.bench.runs[id]
		s.bench.mu.Unlock()
		if run == nil {
			b, err := s.benchmark(r.Context(), id)
			if err == nil {
				err = conflict("压测已经结束")
			}
			return b, err
		}
		run.cancel(errBenchCancelled)
		// 停容器通常只要一两秒；等一下，返回的就是最终状态。
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			s.bench.mu.Lock()
			gone := s.bench.runs[id] == nil
			s.bench.mu.Unlock()
			if gone {
				break
			}
		}
		return s.benchmark(r.Context(), id)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// CreateBenchmark 校验后开始压测。
func (s *Server) CreateBenchmark(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.Benchmark, error) {
		var in api.BenchmarkInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Benchmark{}, err
		}
		return s.createBenchmark(r.Context(), in)
	}()
	reply(w, r, http.StatusCreated, out, err)
}

func (s *Server) createBenchmark(ctx context.Context, in api.BenchmarkInput) (api.Benchmark, error) {
	var none api.Benchmark
	if in.Baseline != "" {
		old, err := s.benchmark(ctx, in.Baseline)
		if err != nil {
			return none, err
		}
		if !sees(ctx, old.Project) {
			return none, notFound("压测", in.Baseline)
		}
		again := old.Input
		again.Baseline, again.Confirm, again.Replica, again.Slo = in.Baseline, in.Confirm, in.Replica, old.Slo
		in = again
	}
	if (in.Deployment == "") == (in.Service == "") {
		return none, invalid("deployment 和 service 要填一个，且只能填一个")
	}
	w, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return none, err
	}
	run := &benchRun{id: wire.ReplicaID(), secret: wire.NewSecret("yb-"), rec: newBenchRecorder()}
	b := api.Benchmark{Id: run.id, Deployment: in.Deployment, Service: in.Service, State: api.BenchPending, Mode: in.Mode, Levels: []api.BenchmarkLevel{}, Warnings: []string{}, CreatedBy: actor(ctx), CreatedAt: time.Now()}
	var kind string
	if in.Service != "" {
		kind, err = s.benchService(ctx, w, &in, &b, run)
	} else {
		kind, err = s.benchDeployment(ctx, w, &in, &b, run)
	}
	if err != nil {
		return none, err
	}
	b.Type = kind
	if err := fillBenchmark(&in, kind); err != nil {
		return none, err
	}
	if in.Tokenizer.Id != "" {
		if err := checkSecret(ctx, s.db, in.Tokenizer.TokenSecret, api.SecretToken); err != nil {
			return none, err
		}
		if err := checkSecretProject(ctx, s.db, b.Project, &api.DeploymentSpec{Model: in.Tokenizer}); err != nil {
			return none, err
		}
	}
	tool, err := bench.ToolFor(s.bench.tools, kind)
	if err != nil {
		return none, invalid("%v", err)
	}
	b.Tool, b.Image = tool.Title+" "+tool.Version, tool.Image
	var shape []bench.Length
	if in.Load.Kind == api.LoadShape {
		if !slices.Contains(tool.Shapes, kind) {
			return none, invalid("这种模型还不能按线上流量形状压测，请改用合成负载")
		}
		if shape, err = s.shapes(ctx, in.Deployment, in.Service, in.Load.Hours); err != nil {
			return none, err
		}
		if len(shape) < 20 {
			return none, invalid("最近 %d 小时只有 %d 条有长度记录的线上请求，不够得出分布；请加长时间范围，或改用合成负载", in.Load.Hours, len(shape))
		}
	}
	b.Shape = bench.ShapeOf(&in.Load, kind, shape)
	b.Slo, b.Input = in.Slo, in
	if in.LevelSeconds < 60 {
		b.Warnings = append(b.Warnings, fmt.Sprintf("每档只压 %d 秒，不到 60 秒，结果只作参考", in.LevelSeconds))
	}
	run.doc = b
	s.bench.mu.Lock()
	defer s.bench.mu.Unlock()
	if s.bench.ctx == nil || s.bench.ctx.Err() != nil {
		return none, unavailable("主控制面正在切换，请稍后重试")
	}
	for _, o := range s.bench.runs {
		for _, d := range run.deployments {
			if slices.Contains(o.deployments, d) {
				return none, conflict("部署 %s 正在压测，请等它结束或先取消", d)
			}
		}
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO benchmarks (id, project, deployment, service, state, doc) VALUES ($1,$2,$3,$4,$5,$6)`, b.Id, b.Project, b.Deployment, b.Service, b.State, b); err != nil {
		if e := (*pgconn.PgError)(nil); errors.As(err, &e) && e.Code == "23505" {
			return none, conflict("它正在压测，请等它结束或先取消")
		}
		return none, err
	}
	auditOf(ctx).object = "benchmark/" + b.Id
	rctx, cancel := context.WithCancelCause(s.bench.ctx)
	run.cancel = cancel
	s.bench.runs[b.Id] = run
	s.bench.wg.Go(func() { s.runBenchmark(rctx, run, tool, shape) })
	return b, nil
}

// benchDeployment 选出要压的副本。默认只压一个，压测期间它不接线上请求。
func (s *Server) benchDeployment(ctx context.Context, w *World, in *api.BenchmarkInput, b *api.Benchmark, run *benchRun) (string, error) {
	d := w.deployment(in.Deployment)
	if d == nil || !sees(ctx, d.Project) {
		return "", notFound("部署", in.Deployment)
	}
	var pick *Replica
	others := 0
	for _, r := range w.byDeployment()[d.Name] {
		if r.State != api.ReplicaRunning || r.Standby {
			if r.ID == in.Replica {
				return "", invalid("%s 现在不能接请求，不能压测", r.title())
			}
			continue
		}
		others++
		switch {
		case in.Replica != "":
			if r.ID == in.Replica {
				pick = r
			}
		case pick == nil || (r.Revision == d.Revision && pick.Revision != d.Revision) || (r.Revision == pick.Revision && w.Inflight[r.ID] < w.Inflight[pick.ID]):
			pick = r // 优先当前修订，其次在途请求最少
		}
	}
	if pick == nil {
		if in.Replica != "" {
			return "", notFound("副本", in.Replica)
		}
		return "", invalid("部署 %s 没有正在运行的副本，不能压测", d.Name)
	}
	if others == 1 && !in.Confirm {
		return "", confirmRequired("部署 %s 只有 %s 可用。压测期间它不接线上请求，这个部署的服务会中断。确认要继续吗？", d.Name, pick.title())
	}
	b.Project, b.Replica, b.ReplicaTitle, b.Revision = d.Project, pick.ID, pick.title(), pick.Revision
	run.replica, run.services, run.deployments = pick.ID, []string{d.Name}, []string{d.Name}
	return cmp.Or(d.Kind, "chat"), nil
}

// benchService 压整个服务，经过分流和负载均衡，会和线上请求抢资源。
func (s *Server) benchService(ctx context.Context, w *World, in *api.BenchmarkInput, b *api.Benchmark, run *benchRun) (string, error) {
	if in.Replica != "" {
		return "", invalid("压整个服务时不能指定副本")
	}
	v, err := store.One[service](ctx, s.db, `SELECT * FROM services WHERE name=$1`, in.Service)
	if err != nil {
		return "", orNotFound(err, "服务", in.Service)
	}
	if !sees(ctx, v.Project) {
		return "", notFound("服务", in.Service)
	}
	kind, ready := "", 0
	by := w.byDeployment()
	for _, t := range v.Spec.Targets {
		d := w.deployment(t.Deployment)
		if d == nil || t.Weight == 0 {
			continue
		}
		run.deployments = append(run.deployments, d.Name)
		kind = cmp.Or(kind, d.Kind)
		for _, r := range by[d.Name] {
			if r.State == api.ReplicaRunning && !r.Standby {
				ready++
			}
		}
	}
	if ready == 0 {
		return "", invalid("服务 %s 没有可用的副本，不能压测", v.Name)
	}
	if !in.Confirm {
		return "", confirmRequired("压测会和服务 %s 的线上请求抢资源，线上的延迟会变高。确认要继续吗？", v.Name)
	}
	b.Project, run.services = v.Project, []string{v.Name}
	return cmp.Or(kind, "chat"), nil
}

// fillBenchmark 补上默认值并校验。
func fillBenchmark(in *api.BenchmarkInput, kind string) error {
	if kind == "image" {
		return invalid("图片生成模型还不能压测和自动调优。可以在体验页看单张用时")
	}
	speech := kind == "asr" || kind == "tts"
	switch in.Mode {
	case api.BenchAuto:
		if len(in.Levels) > 0 {
			return invalid("自动找上限时不用填档位")
		}
		in.MaxConcurrency = cmp.Or(in.MaxConcurrency, 512)
		if in.MaxConcurrency < 1 || in.MaxConcurrency > 10000 {
			return invalid("最大并发要在 1 到 10000 之间")
		}
	case api.BenchConcurrency, api.BenchRate:
		if len(in.Levels) == 0 || len(in.Levels) > maxLevels {
			return invalid("请填 1 到 %d 个档位", maxLevels)
		}
		for _, v := range in.Levels {
			if !(v > 0 && v <= 10000) || (in.Mode == api.BenchConcurrency && v != math.Trunc(v)) {
				return invalid("档位 %v 不对：并发要是 1 到 10000 的整数，请求率要大于 0", v)
			}
		}
		slices.Sort(in.Levels)
	default:
		return invalid("mode 要是 concurrency、rate 或 auto")
	}
	in.LevelSeconds = cmp.Or(in.LevelSeconds, 60)
	if in.LevelSeconds < 5 || in.LevelSeconds > 3600 {
		return invalid("每档时长要在 5 到 3600 秒之间")
	}
	if in.WarmupSeconds == nil {
		in.WarmupSeconds = new(int)
		*in.WarmupSeconds = 30
	}
	if *in.WarmupSeconds < 0 || *in.WarmupSeconds > 600 {
		return invalid("预热时长要在 0 到 600 秒之间")
	}
	l := &in.Load
	if speech {
		if l.Kind != "" && *l != (api.BenchmarkLoad{Kind: api.LoadSynthetic}) {
			return invalid("语音模型用内置的文本和音频压测，不能指定长度或流量形状")
		}
		l.Kind = api.LoadSynthetic
	} else {
		l.Kind = cmp.Or(l.Kind, api.LoadSynthetic)
		switch l.Kind {
		case api.LoadShape:
			if l.InputTokens != 0 || l.OutputTokens != 0 || l.SharedPrefixTokens != 0 {
				return invalid("按线上流量形状压测时，不能再指定长度")
			}
			l.Hours = cmp.Or(l.Hours, 24)
			if l.Hours < 1 || l.Hours > 720 {
				return invalid("流量的时间范围要在 1 到 720 小时之间")
			}
		case api.LoadSynthetic:
			l.Hours, l.InputTokens = 0, cmp.Or(l.InputTokens, 1024)
			if kind == "chat" {
				l.OutputTokens = cmp.Or(l.OutputTokens, 256)
			} else {
				l.OutputTokens, l.SharedPrefixTokens = 0, 0
			}
			if l.InputTokens < 1 || l.InputTokens > 1<<21 || l.OutputTokens < 0 || l.OutputTokens > 1<<20 || l.SharedPrefixTokens < 0 || l.SharedPrefixTokens > 1<<20 {
				return invalid("输入、输出或前缀的长度超出范围")
			}
		default:
			return invalid("load.kind 要是 synthetic 或 shape")
		}
	}
	if kind == "tts" {
		in.Language = cmp.Or(in.Language, api.BenchZh)
		if in.Language != api.BenchZh && in.Language != api.BenchEn {
			return invalid("language 要是 zh 或 en")
		}
	} else {
		in.Language, in.Voice = "", ""
	}
	if len(in.Slo) == 0 {
		in.Slo = bench.DefaultSLO(kind)
	}
	seen := map[api.SloMetric]bool{}
	for _, t := range in.Slo {
		if !slices.Contains(bench.Metrics(kind), t.Metric) || seen[t.Metric] || !(t.Max > 0) || math.IsInf(t.Max, 0) {
			return invalid("SLO 目标 %s 不对：%s 模型可以用 %v，每个指标一条，数值大于 0", t.Metric, kind, bench.Metrics(kind))
		}
		seen[t.Metric] = true
	}
	return nil
}

// ---------- 运行 ----------

// benchLoop 在任期内接受压测，并定期更新余量。
func (s *Server) benchLoop(ctx context.Context) {
	b := &s.bench
	// 前任没做完的压测不会再有结果；临时密钥只在它的内存里，副本已经自动恢复转发。
	if err := s.failStale(ctx); err != nil && ctx.Err() == nil {
		slog.Error("清理中断的压测失败", "err", err)
	}
	if err := s.failStaleTunings(ctx); err != nil && ctx.Err() == nil {
		slog.Error("清理中断的调优失败", "err", err)
	}
	s.tune.mu.Lock()
	s.tune.runs = map[string]*tuneRun{}
	s.tune.mu.Unlock()
	b.mu.Lock()
	b.ctx, b.runs = ctx, map[string]*benchRun{}
	b.mu.Unlock()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if err := s.updateHeadroom(ctx); err != nil && ctx.Err() == nil {
			slog.Error("更新余量失败", "err", err)
		}
		select {
		case <-ctx.Done():
			b.mu.Lock()
			b.ctx = nil
			b.mu.Unlock()
			b.wg.Wait()
			return
		case <-t.C:
		}
	}
}

func (s *Server) failStale(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `UPDATE benchmarks SET state='failed', doc=doc || jsonb_build_object('state', 'failed', 'message', '控制面重启或切换，压测中断', 'finishedAt', now())
		WHERE state IN ('pending','preparing','running')`)
	return err
}

func (r *benchRun) say(format string, a ...any) {
	r.mu.Lock()
	r.doc.Message = fmt.Sprintf(format, a...)
	r.mu.Unlock()
}

func (s *Server) saveRun(ctx context.Context, r *benchRun, timeline bool) error {
	r.mu.Lock()
	doc := r.doc
	r.mu.Unlock()
	var tl any
	if timeline {
		tl = store.JSON(r.rec.timeline())
	}
	_, err := s.db.Exec(ctx, `UPDATE benchmarks SET state=$2, doc=$3, timeline=coalesce($4::jsonb, timeline) WHERE id=$1`, r.id, doc.State, doc, tl)
	return err
}

// runBenchmark 执行一次压测，并保证结束时副本恢复转发、结果写库。
func (s *Server) runBenchmark(ctx context.Context, r *benchRun, tool *bench.Tool, shape []bench.Length) {
	defer r.cancel(nil)
	untap := s.metrics.tap(r.rec)
	err := s.doBenchmark(ctx, r, tool, shape)
	untap()
	if cause := context.Cause(ctx); err != nil && cause != nil {
		err = cause
	}
	r.mu.Lock()
	node := r.node
	r.active, r.nodes = false, nil
	now := time.Now()
	r.doc.FinishedAt = now
	switch {
	case err == nil:
		r.doc.State = api.BenchSucceeded
	case errors.Is(err, errBenchCancelled):
		r.doc.State, r.doc.Message = api.BenchCancelled, "已取消"
	case ctx.Err() != nil:
		r.doc.State, r.doc.Message = api.BenchFailed, "控制面重启或切换，压测中断"
	default:
		r.doc.State, r.doc.Message = api.BenchFailed, err.Error()
	}
	doc := r.doc
	r.mu.Unlock()
	s.wake() // 副本放回转发列表
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	if err != nil && node != "" {
		if _, e := s.nodes.call(bg, node, bench.CmdStop, bench.StopArgs{ID: r.id}, 10*time.Second, nil); e != nil {
			slog.Warn("停止压测容器失败", "node", node, "err", e)
		}
	}
	if e := s.saveRun(bg, r, true); e != nil {
		slog.Error("保存压测结果失败", "benchmark", r.id, "err", e)
	}
	s.bench.mu.Lock()
	delete(s.bench.runs, r.id)
	s.bench.mu.Unlock()
	if ctx.Err() == nil {
		if e := s.updateHeadroom(bg); e != nil {
			slog.Error("更新余量失败", "err", e)
		}
	}
	object := "service/" + doc.Service
	if doc.Deployment != "" {
		object = depObj(doc.Deployment)
	}
	switch doc.State {
	case api.BenchSucceeded:
		s.emit(bg, api.LevelGood, object, "BenchmarkDone", "压测完成："+doc.Message)
	case api.BenchFailed:
		s.emit(bg, api.LevelWarn, object, "BenchmarkFailed", "压测失败："+doc.Message)
	}
}

func (s *Server) doBenchmark(ctx context.Context, r *benchRun, tool *bench.Tool, shape []bench.Length) error {
	r.mu.Lock()
	r.doc.State, r.doc.StartedAt = api.BenchPreparing, time.Now()
	in, kind := r.doc.Input, r.doc.Type
	r.mu.Unlock()
	w, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return err
	}
	if w.Gateways == 0 {
		return errors.New("没有网关连接到控制面，压测流量要经过网关")
	}
	var targets []string // 给调用方的地址在节点上不一定能访问，例如经过公网域名；由节点挑第一个通的
	for _, t := range []string{s.globalSettings().GatewayAddress, s.cfg.GatewayPublicURL, s.cfg.GatewayURL} {
		if t = strings.TrimRight(t, "/"); t != "" && !slices.Contains(targets, t) {
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		return errors.New("不知道网关的地址，请在设置里填写网关地址")
	}
	under, rev, device := s.watchTargets(w, r)
	if len(under) == 0 {
		return errors.New("被测副本已经不在了")
	}
	var ref *api.ModelRef
	if tool.Tokenizer {
		if ref, err = s.tokenizerRef(ctx, &in, rev); err != nil {
			return err
		}
	}
	node, target, err := s.prepareBench(ctx, w, r, tool, ref, under, targets)
	if err != nil {
		return err
	}
	// 准备好了再摘出副本，让它少停一会儿。
	r.mu.Lock()
	r.active = true
	r.nodes = []string{node}
	for _, x := range under {
		for _, m := range x.Members {
			r.nodes = append(r.nodes, m.Node)
		}
	}
	r.doc.State = api.BenchRunning
	r.mu.Unlock()
	r.rec.mu.Lock()
	r.rec.client = node
	r.rec.mu.Unlock()
	if err := s.isolate(ctx, r); err != nil {
		return err
	}
	if err := s.saveRun(ctx, r, false); err != nil {
		return err
	}
	x := &levelRunner{s: s, r: r, tool: tool, node: node, under: under, shape: shape, ref: ref,
		plan: bench.Plan{Type: kind, Target: target, Model: r.services[0], Rate: in.Mode == api.BenchRate, Input: in.Load.InputTokens, Output: in.Load.OutputTokens,
			Prefix: in.Load.SharedPrefixTokens, Shape: shape, Language: string(in.Language), Voice: in.Voice, Token: r.secret}}
	if err := x.all(ctx, &in); err != nil {
		return err
	}
	return s.conclude(ctx, r, rev, device)
}

// watchTargets 登记要采集指标的副本和卡，并记下同卡的其他副本。
func (s *Server) watchTargets(w *World, r *benchRun) (under []*Replica, rev *Revision, device string) {
	by := w.byDeployment()
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	cards := map[string]bool{}
	for _, name := range r.deployments {
		d := w.deployment(name)
		if d == nil {
			continue
		}
		for _, x := range by[name] {
			if x.State != api.ReplicaRunning || x.Standby || (r.replica != "" && x.ID != r.replica) {
				continue
			}
			under = append(under, x)
			rev, device = d.Revisions[x.Revision], deviceKey(w, x)
			title := x.title()
			if len(r.deployments) > 1 {
				title = name + " " + title
			}
			for _, m := range x.Members {
				r.rec.members[memberKey(x.ID, int32(m.Rank))] = title //nolint:gosec // 编号很小
				n := w.Nodes[m.Node]
				if n == nil {
					continue
				}
				for _, c := range n.Devices {
					if slices.Contains(m.Devices, c.UUID) {
						cards[c.UUID] = true
						r.rec.devices[m.Node+"/"+c.UUID] = fmt.Sprintf("%s 卡 %d", m.Node, c.Index)
					}
				}
			}
		}
	}
	var shared []string
	for _, x := range w.Replicas {
		if slices.Contains(under, x) || x.gone || !x.holdsDevices() {
			continue
		}
		for _, m := range x.Members {
			if slices.ContainsFunc(m.Devices, func(u string) bool { return cards[u] }) {
				st := s.metrics.engineStats(x.ID, m.Rank)
				text := x.Deployment + " " + x.title()
				if st.Running != nil && st.Waiting != nil {
					text += fmt.Sprintf("（运行中 %.0f，排队 %.0f）", *st.Running, *st.Waiting)
				}
				shared = append(shared, text)
			}
		}
	}
	if len(shared) > 0 {
		r.warn("同一张卡上还有其他副本，会互相影响：%s", strings.Join(shared, "、"))
	}
	return under, rev, device
}

func (r *benchRun) warn(format string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := fmt.Sprintf(format, a...); !slices.Contains(r.doc.Warnings, m) {
		r.doc.Warnings = append(slices.Clone(r.doc.Warnings), m)
	}
}

// tokenizerRef 是 tokenizer 的来源：默认取被测模型仓库里的 tokenizer 文件，不下载权重。
func (s *Server) tokenizerRef(ctx context.Context, in *api.BenchmarkInput, rev *Revision) (*api.ModelRef, error) {
	ref := in.Tokenizer
	if ref.Id == "" {
		if rev == nil {
			return nil, errors.New("找不到被测副本的修订")
		}
		ref = rev.Spec.Model
	}
	if ref.Source == api.SourceLocal || ref.Source == api.SourceImported {
		return &ref, nil
	}
	ref.Include, ref.Exclude = bench.TokenizerFiles, nil
	if in.Tokenizer.Id != "" {
		env, _ := s.effective(nil, nil)
		h := s.identify(ctx, ref, env, "")
		if h.Revision == "" {
			return nil, fmt.Errorf("查不到 tokenizer 仓库 %s 的版本：%s", ref.Id, strings.Join(h.Warnings, "；"))
		}
		ref.Revision = h.Revision
	}
	return &ref, nil
}

type nodeImages struct {
	Name   string           `db:"name"`
	Images []api.ImageEntry `db:"images"`
}

// hasImage 判断节点上有没有某个镜像，按节点的镜像地址改写规则比较。
func (s *Server) hasImage(n *Node, have []api.ImageEntry, image string) bool {
	env, _ := s.effective(n, nil)
	ref, err := launch.RewriteImage(image, env.ImageRewrites)
	if err != nil {
		return false
	}
	full, err := launch.Normalize(ref)
	return err == nil && slices.ContainsFunc(have, func(e api.ImageEntry) bool { return e.Ref == full })
}

// prepareBench 选一台节点运行压测容器，并在上面拉好镜像和 tokenizer。优先选不承载被测副本的节点，避免抢 CPU。
func (s *Server) prepareBench(ctx context.Context, w *World, r *benchRun, tool *bench.Tool, ref *api.ModelRef, under []*Replica, targets []string) (name, target string, err error) {
	type cand struct {
		name string
		key  [5]int // 依次比较：承载被测副本、已有别的压测、没有压测镜像、占着卡的副本数、CPU
	}
	online := s.nodes.online()
	rows, err := store.Many[nodeImages](ctx, s.db, `SELECT name, images FROM nodes`)
	if err != nil {
		return "", "", err
	}
	images := map[string][]api.ImageEntry{}
	for _, x := range rows {
		images[x.Name] = x.Images
	}
	var cs []cand
	var tight []string
	for name, n := range w.Nodes {
		if !slices.Contains(online, name) || n.State != api.NodeOnline || n.Maintenance || n.Busy != "" {
			continue
		}
		c := cand{name: name}
		if ref != nil && ref.Source == api.SourceImported && !w.Cached[name][wire.ModelID(*ref)] {
			continue // 已导入的模型不能下载，只能用有它的节点
		}
		if !s.hasImage(n, images[name], tool.Image) {
			if s.diskTight(n) {
				tight = append(tight, name)
				continue // 压测镜像有好几 GB，拉下来会把磁盘占满
			}
			c.key[2] = 1
		}
		if slices.ContainsFunc(under, func(x *Replica) bool { return x.on(name) }) {
			c.key[0] = 1
		}
		if s.bench.each(func(o *benchRun) bool { return o != r && o.node == name }) {
			c.key[1] = 1
		}
		for _, x := range w.Replicas {
			if x.on(name) && x.holdsDevices() {
				c.key[3]++
			}
		}
		if cpu, ok := average(s.metrics.points(nodeObj(name), "cpu_percent", time.Now().Unix()-120)); ok {
			c.key[4] = int(cpu)
		}
		cs = append(cs, c)
	}
	slices.SortFunc(cs, func(a, b cand) int {
		return cmp.Or(slices.Compare(a.key[:], b.key[:]), strings.Compare(a.name, b.name))
	})
	if len(cs) == 0 {
		if len(tight) > 0 {
			slices.Sort(tight)
			return "", "", fmt.Errorf("没有可以运行压测容器的节点：%s 的磁盘已超过清理水位，又没有压测镜像 %s。请先清理磁盘", strings.Join(tight, "、"), tool.Image)
		}
		return "", "", errors.New("没有可以运行压测容器的节点。节点要在线、不在维护；已导入的模型还要求节点上有它的缓存")
	}
	// 前几台都不行时，最后再试承载被测副本的节点。
	if i := slices.IndexFunc(cs, func(c cand) bool { return c.key[0] == 1 }); i > 3 {
		cs = append(cs[:3:3], cs[i])
	}
	var errs []string
	for _, c := range cs[:min(len(cs), 4)] {
		r.mu.Lock()
		r.node = c.name
		r.doc.Node = c.name
		if ref != nil {
			r.token = ref.TokenSecret
		}
		r.mu.Unlock()
		r.say("正在 %s 上准备压测工具", c.name)
		if err := s.saveRun(ctx, r, false); err != nil {
			return "", "", err
		}
		if err := s.shipToken(ctx, r); err != nil {
			return "", "", err
		}
		res, err := s.nodes.call(ctx, c.name, bench.Cmd, bench.Args{ID: r.id, Prepare: true, Targets: targets, Job: bench.Job{Image: tool.Image}, Model: ref}, benchPrepare, func(p *pb.CommandResult) { r.say("%s：%s", c.name, p.Message) })
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if err == nil {
			var got bench.Result
			if len(res.DataJson) > 0 {
				if err := json.Unmarshal(res.DataJson, &got); err != nil {
					return "", "", err
				}
			}
			if c.key[0] == 1 {
				r.warn("没有别的节点可用，压测工具和被测副本在同一台节点 %s 上，结果可能不可信", c.name)
			}
			return c.name, cmp.Or(got.Target, targets[0]), nil
		}
		errs = append(errs, c.name+"："+err.Error())
	}
	return "", "", fmt.Errorf("准备压测工具失败：%s", strings.Join(errs, "；"))
}

// shipToken 等节点收到下载 tokenizer 要用的访问令牌。
func (s *Server) shipToken(ctx context.Context, r *benchRun) error {
	if r.token == "" {
		return nil
	}
	s.wake()
	select {
	case <-time.After(2*s.cfg.Tick + time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isolate 等网关换上新快照，并等被测副本上已有的请求结束。
func (s *Server) isolate(ctx context.Context, r *benchRun) error {
	if r.replica != "" {
		r.say("正在把副本从转发里摘出，等已有的请求结束")
	}
	s.wake()
	id := "benchmark-" + r.id
	start := time.Now()
	var pushed time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if pushed.IsZero() {
			if s.gateways.hasKey(id) {
				pushed = time.Now()
			} else if time.Since(start) > 30*time.Second {
				return errors.New("网关没有收到压测的临时密钥")
			}
			continue
		}
		if r.replica == "" {
			if time.Since(pushed) > time.Second {
				return nil
			}
			continue
		}
		n, _ := s.gateways.inflight()
		// 在途数最多延迟 5 秒上报，刚摘出时的 0 可能是旧的。
		if time.Since(pushed) > min(6*time.Second, 3*s.cfg.Tick) && n[r.replica] == 0 {
			return nil
		}
		if time.Since(pushed) > benchDrain {
			r.warn("等了 %s，被测副本上仍有 %d 个线上请求，结果会受影响", human(benchDrain), n[r.replica])
			return nil
		}
	}
}

// hasKey 判断每一份快照里是不是都有这把密钥。
func (h *gatewayHub) hasKey(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range h.views {
		if !slices.ContainsFunc(v.snapshot.Keys, func(k *pb.GwKey) bool { return k.Id == id }) {
			return false
		}
	}
	return len(h.views) > 0
}

// levelRunner 逐档施加负载。
type levelRunner struct {
	s     *Server
	r     *benchRun
	tool  *bench.Tool
	node  string
	under []*Replica
	shape []bench.Length
	ref   *api.ModelRef
	plan  bench.Plan
	per   float64 // 上一次实测的每单位负载的请求率，用来估算请求数
	runs  int
}

func (x *levelRunner) all(ctx context.Context, in *api.BenchmarkInput) error {
	first := 1.0
	if len(in.Levels) > 0 {
		first = in.Levels[0]
	}
	if n := *in.WarmupSeconds; n > 0 {
		x.r.say("正在预热，约 %d 秒", n)
		res, _, err := x.once(ctx, first, float64(n))
		if err != nil {
			return err
		}
		if l := bench.Summarize(res, in.Slo); l.Requests > 0 && l.Requests == l.Errors {
			return fmt.Errorf("预热的请求全部失败：%s", strings.Join(l.ErrorSamples, "；"))
		}
	}
	for i := 0; ; i++ {
		var load float64
		phase := api.LevelFixed
		if in.Mode == api.BenchAuto {
			var ok bool
			if load, phase, ok = bench.Next(x.r.doc.Levels, in.MaxConcurrency); !ok || i >= maxLevels {
				return nil
			}
		} else if i == len(in.Levels) {
			return nil
		} else {
			load = in.Levels[i]
		}
		what := "并发"
		if in.Mode == api.BenchRate {
			what = "每秒请求数"
		}
		x.r.say("第 %d 档：%s %g，约 %d 秒", i+1, what, load, in.LevelSeconds)
		l, sig, err := x.level(ctx, load, float64(in.LevelSeconds), in.Slo)
		if err != nil {
			return err
		}
		l.Phase = phase
		x.r.signals = append(x.r.signals, sig)
		x.r.mu.Lock()
		x.r.doc.Levels = append(slices.Clone(x.r.doc.Levels), *l)
		x.r.mu.Unlock()
		if i == 0 && l.Requests == l.Errors {
			return fmt.Errorf("第一档的请求全部失败：%s", strings.Join(l.ErrorSamples, "；"))
		}
		if err := x.s.saveRun(ctx, x.r, true); err != nil {
			return err
		}
	}
}

// level 压一档。只能指定请求数的工具，第一次估少了就按实测的速率再来一次，保证时长够。
func (x *levelRunner) level(ctx context.Context, load, seconds float64, slo []api.SloTarget) (*api.BenchmarkLevel, bench.Signals, error) {
	for try := 0; ; try++ {
		res, start, err := x.once(ctx, load, seconds)
		if err != nil {
			return nil, bench.Signals{}, err
		}
		if x.tool.Counted && res.Seconds < 0.8*seconds && try < 2 && x.per > 0 {
			continue
		}
		l := bench.Summarize(res, slo)
		l.Load, l.StartedAt = load, start
		from := start.Unix()
		sig, cpu := x.r.rec.signals(from, from+int64(res.Seconds))
		l.PeakKvUsage, l.PeakWaiting, l.Preemptions, l.DeviceUtilization, l.ClientCpu = sig.KV, sig.Waiting, sig.Preemptions, sig.Util, cpu
		if cpu > 80 {
			x.r.warn("压测机 %s 的 CPU 用了 %.0f%%，客户端可能是瓶颈，结果可能不可信", x.node, cpu)
		}
		if x.tool.Counted && res.Seconds < 0.8*seconds {
			x.r.warn("负载 %g 只压了 %.0f 秒，时间偏短", load, res.Seconds)
		}
		return &l, sig, nil
	}
}

// once 在节点上运行一次压测工具，返回结果和负载真正开始的时间。
func (x *levelRunner) once(ctx context.Context, load, seconds float64) (*bench.Result, time.Time, error) {
	x.runs++
	p := x.plan
	p.Load, p.Seconds, p.Seed = load, seconds, x.runs*1000+int(time.Now().Unix()%1000)
	est := load // 还没有实测值时，假设每个并发每秒完成一个请求
	if x.per > 0 {
		est = x.per * load
	}
	if p.Rate {
		est = load
	}
	p.Count = bench.Count(est*1.1, seconds, load)
	if p.Rate {
		p.Count = bench.Count(est, seconds, 1)
	}
	job, err := x.tool.Build(&p)
	if err != nil {
		return nil, time.Time{}, err
	}
	if err := x.alive(ctx); err != nil {
		return nil, time.Time{}, err
	}
	stop := x.sampleInflight(ctx)
	// 只能指定请求数的工具可能估多了，给它三倍时间。
	limit := time.Duration(seconds)*time.Second*3 + benchOverhead
	r, err := x.s.nodes.call(ctx, x.node, bench.Cmd, bench.Args{ID: x.r.id, Job: *job, Model: x.ref}, limit, nil)
	stop()
	if err != nil {
		return nil, time.Time{}, err
	}
	if err := x.alive(ctx); err != nil {
		return nil, time.Time{}, err
	}
	var res bench.Result
	if err := json.Unmarshal(r.DataJson, &res); err != nil {
		return nil, time.Time{}, fmt.Errorf("节点返回的压测结果无法解析：%w", err)
	}
	start := time.Now().Add(-time.Duration(res.Seconds * float64(time.Second)))
	done, low := 0, math.Inf(1)
	for _, q := range res.Records {
		if q.Start > 1e9 {
			low = min(low, q.Start)
		}
		if q.Error == "" && !q.Cut {
			done++
		}
	}
	if !math.IsInf(low, 1) {
		start = time.UnixMilli(int64(low * 1000))
	}
	if res.Seconds > 0 && done > 0 {
		x.per = float64(done) / res.Seconds / load
	}
	x.r.rec.requests(&res)
	x.r.mu.Lock()
	x.r.doc.Command = res.Command
	x.r.mu.Unlock()
	return &res, start, nil
}

// alive 确认被测副本还是原来那个、还在运行；中途被重启或缩掉的结果没有意义。
func (x *levelRunner) alive(ctx context.Context) error {
	for _, u := range x.under {
		var state string
		var gen int
		err := x.s.db.QueryRow(ctx, `SELECT state, generation FROM replicas WHERE id=$1`, u.ID).Scan(&state, &gen)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("被测的%s已经停止，压测中断", u.title())
		case err != nil:
			return err
		case api.ReplicaState(state) != api.ReplicaRunning || gen != u.Generation:
			return fmt.Errorf("被测的%s重启或正在停止，压测中断", u.title())
		}
	}
	return nil
}

// sampleInflight 每秒记下网关上报的在途请求数。
func (x *levelRunner) sampleInflight(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				n, _ := x.s.gateways.inflight()
				sum := 0
				for _, u := range x.under {
					sum += n[u.ID]
				}
				x.r.rec.mu.Lock()
				x.r.rec.put("inflight", "个", "网关", "gateway", false, now.Unix(), float64(sum))
				x.r.rec.mu.Unlock()
			}
		}
	}()
	return func() { cancel(); <-done }
}

// conclude 得出安全容量和瓶颈，生成容量档案。
func (s *Server) conclude(ctx context.Context, r *benchRun, rev *Revision, device string) error {
	r.mu.Lock()
	b := &r.doc
	at, c := bench.Safe(b.Levels)
	var sig bench.Signals
	over, met := overLevel(b.Levels, at)
	if over >= 0 {
		sig = r.signals[over]
	}
	b.Bottleneck = bench.Bottleneck(sig, met)
	if at < 0 {
		b.Message = "没有一档达到目标，得不出安全容量"
		r.mu.Unlock()
		return nil
	}
	b.SafeLevel, b.Capacity = &at, c
	if b.Mode == api.BenchRate { // 固定请求率时，并发数由排队论的平均值估出
		l := &b.Levels[at]
		b.Capacity.Concurrency = math.Round(l.RequestRate*l.Latency.P50/100) / 10
	}
	what := fmt.Sprintf("并发 %g", b.Levels[at].Load)
	if b.Mode == api.BenchRate {
		what = fmt.Sprintf("每秒 %g 个请求", b.Levels[at].Load)
	}
	b.Message = "安全容量是" + what
	if c.LowerBound {
		b.Message = "安全容量不低于" + what
	}
	if b.Capacity.TokenRate > 0 {
		b.Message += fmt.Sprintf("，约 %.0f token/秒", b.Capacity.TokenRate)
	}
	doc := *b
	r.mu.Unlock()
	if c.Unstable {
		r.warn("复测和第一次的差距超过 10%%，或者复测没有达标，结果不稳定")
	}
	if doc.Deployment == "" || rev == nil {
		return nil // 整个服务包含多种配置，不产出单副本的档案
	}
	id, err := s.saveProfile(ctx, &doc, rev, device)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.doc.ProfileId = id
	r.mu.Unlock()
	return nil
}

// overLevel 找出最能说明瓶颈的一档：刚超出安全容量的那一档；没有更高的档位时用最高的一档。met 表示没有压到上限。
func overLevel(ls []api.BenchmarkLevel, safe int) (at int, met bool) {
	best := -1
	for i := range ls {
		if safe >= 0 && ls[i].Load <= ls[safe].Load {
			continue
		}
		if best < 0 || ls[i].Load < ls[best].Load {
			best = i
		}
	}
	if best >= 0 {
		return best, false // 更高的负载没有带来更多达标的吞吐
	}
	return safe, true
}
