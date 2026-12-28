// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// 重试规则见设计 03“失败诊断”。
var retryDelays = []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}

const (
	maxPortRetries = 10
	stableAfter    = 10 * time.Minute // 运行这么久之后再失败，重新计算重试次数
	defaultStall   = time.Minute
	diagnoseLines  = 2000
	stopGrace      = 30
)

// member 管理一个成员从准备到停止的全过程，每个成员一个协程。
type member struct {
	a          *Agent
	key        memberKey
	generation int32
	spec       api.DeploymentSpec
	engine     api.EngineVersionSpec
	settings   api.EnvSettings

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu        sync.Mutex
	d         *pb.DesiredMember
	state     string
	phase     api.Phase
	progress  float64
	message   string
	diag      *api.Diagnosis
	container string
	scraping  bool // 引擎的指标接口可以抓取
	stall     stallWatch
	held      []string // 正在使用的模型和适配器缓存

	dropCache bool // 上次带着编译缓存启动失败，下次先清空它；只由启动流程读写

	// unlock 释放同一张卡的启动锁；接管还没就绪的容器时，由调和循环提前加锁。
	unlock func()
}

// failure 是一次启动或运行失败。
type failure struct {
	source           string
	phase            api.Phase
	lines            []string
	exit             int
	diag             *api.Diagnosis // 已有确定结论时直接使用，不再匹配规则
	noRetry, newPort bool
	free             bool // 主机或 Docker 重启造成的，不计入重试次数
}

func (f *failure) Error() string {
	if f.diag != nil {
		return f.diag.Title
	}
	if len(f.lines) > 0 {
		return f.lines[len(f.lines)-1]
	}
	return "容器已退出"
}

func newMember(a *Agent, k memberKey, d *pb.DesiredMember) (*member, error) {
	m := &member{a: a, key: k, generation: d.Generation, d: d, state: wire.MemberStarting, phase: api.PhaseImage, done: make(chan struct{}), unlock: func() {}}
	set := d.SettingsJson
	if len(set) == 0 {
		set = []byte("{}")
	}
	if err := errors.Join(json.Unmarshal(d.SpecJson, &m.spec), json.Unmarshal(d.EngineJson, &m.engine), json.Unmarshal(set, &m.settings)); err != nil {
		return nil, fmt.Errorf("清单里的成员 %s 格式不对：%w", k, err)
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

func (m *member) desired() *pb.DesiredMember { m.mu.Lock(); defer m.mu.Unlock(); return m.d }

// update 换上新清单里的内容，并记下最近一次列入清单的纪元。
func (m *member) update(d *pb.DesiredMember, epoch uint64) {
	m.mu.Lock()
	m.d = d
	m.mu.Unlock()
	if st, ok := m.a.st.member(m.key); ok && st.Epoch != epoch {
		_ = m.a.st.updateMember(m.key, func(s *memberState) { s.Epoch = epoch })
	}
}

// set 修改显示状态。
func (m *member) set(state string, phase api.Phase, progress float64, msg string) {
	m.mu.Lock()
	changed := m.state != state || m.phase != phase || m.message != msg || math.Abs(m.progress-progress) >= 0.01
	if m.state != wire.MemberStopping {
		m.state, m.phase, m.progress, m.message = state, phase, progress, msg
	}
	m.mu.Unlock()
	if changed {
		m.a.statusChanged()
	}
}

func (m *member) report() *pb.MemberStatus {
	st, _ := m.a.st.member(m.key)
	m.mu.Lock()
	defer m.mu.Unlock()
	r := &pb.MemberStatus{ReplicaId: m.key.Replica, Rank: m.key.Rank, Generation: m.generation, State: m.state, Phase: string(m.phase), Progress: m.progress, Message: m.message,
		Attempt: int32(max(st.Attempt, 1)), ContainerId: m.container} //nolint:gosec // 次数很小
	if st.Generation == m.generation {
		r.Port, r.DistPort, r.Address, r.EngineKey, r.Command = int32(st.Port), int32(st.DistPort), st.Address, st.EngineKey, st.Command //nolint:gosec // 端口不超过 65535
		r.ColdStartSeconds, r.ReadyUnixMs = st.ColdStart, st.ReadyAt
	}
	r.NoRetry = m.state == wire.MemberFailed && st.NoRetry
	if m.diag != nil {
		r.DiagnosisJson = toJSON(m.diag)
	}
	return r
}

// stop 停止成员并删除容器，立即返回；完成后从节点代理的成员表里移除。
func (m *member) stop() {
	m.once.Do(func() {
		m.mu.Lock()
		m.state, m.message = wire.MemberStopping, "正在停止"
		m.mu.Unlock()
		m.cancel()
		m.a.statusChanged()
		go func() {
			<-m.done
			for {
				err := m.removeContainers(context.Background())
				if err == nil {
					break
				}
				slog.Error("停止容器失败，稍后重试", "member", m.key, "err", err)
				time.Sleep(5 * time.Second)
			}
			_ = m.a.st.dropMember(m.key)
			m.a.finished(m)
		}()
	})
}

// detach 不再管理这个成员，但保留容器。
func (m *member) detach() { m.once.Do(m.cancel) }

// removeContainers 删除这个成员的全部容器。
func (m *member) removeContainers(ctx context.Context) error {
	cs, err := m.a.dk.owned(ctx, "member")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if labelKey(c.Labels) == m.key {
			if err := m.a.dk.remove(ctx, c.ID, stopGrace); err != nil {
				return err
			}
		}
	}
	m.mu.Lock()
	m.container, m.scraping = "", false
	m.mu.Unlock()
	return nil
}

func (m *member) object() string { return "deployment/" + m.desired().Deployment }

func (m *member) title() string {
	d := m.desired()
	if d.Size > 1 {
		return fmt.Sprintf("副本 %d 的成员 %d", d.ReplicaIndex, d.Rank)
	}
	return fmt.Sprintf("副本 %d", d.ReplicaIndex)
}

// grouped 表示这是跨节点副本的成员。这种成员失败后不在本机重试：
// 引擎的分布式环境要全部成员一起重建，由控制面提高 generation 整组重来。
func (m *member) grouped() bool { return m.desired().Size > 1 }

// run 是成员的主循环：启动、监视、失败后诊断和重试。existing 是要接管的容器，可以为空。
func (m *member) run(existing string) {
	defer close(m.done)
	defer m.releaseModel()
	defer func() { m.unlock() }()
	ctx := m.ctx
	st, ok := m.a.st.member(m.key)
	if !ok || st.Generation != m.generation {
		st = memberState{Generation: m.generation, Attempt: 1, EngineKey: wire.NewSecret("ek-")}
		existing = ""
	}
	st.Epoch = m.a.epoch()
	if err := m.a.st.updateMember(m.key, func(s *memberState) { *s = st }); err != nil {
		slog.Error("保存成员状态失败", "err", err)
	}
	m.mu.Lock()
	m.diag = st.Diagnosis
	m.mu.Unlock()
	if st.Failed {
		m.set(wire.MemberFailed, failedPhase(st.Diagnosis), 0, st.Message)
		return
	}
	skip := map[int]bool{}
	for portRetries := 0; ; {
		began := time.Now()
		f := m.attempt(ctx, existing, skip)
		existing = ""
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		m.scraping = false
		cid := m.container
		m.mu.Unlock()
		if f.free && m.grouped() {
			f = &failure{phase: f.phase, diag: &api.Diagnosis{Code: "member_lost", Title: "成员的容器在主机或 Docker 重启后停止", Advice: "平台会把这个副本的全部成员一起重启。"}}
		}
		if f.free {
			slog.Info("主机或 Docker 重启过，重新启动引擎", "member", m.key)
			if m.sleep(time.Second) != nil {
				return
			}
			continue
		}
		dg := m.diagnose(f)
		st, _ = m.a.st.member(m.key)
		what := fmt.Sprintf("第 %d 次启动失败（%s 后）", st.Attempt, time.Since(began).Round(time.Second))
		if st.Ready {
			up := time.Since(time.UnixMilli(st.ReadyAt))
			what = fmt.Sprintf("运行 %s 后退出", up.Round(time.Second))
			if up >= stableAfter {
				st.Attempt = 1
			}
		}
		m.a.event(api.LevelSerious, m.object(), "ReplicaAttemptFailed", fmt.Sprintf("%s %s：%s", m.title(), what, dg.Title))
		var wait time.Duration
		switch {
		case m.grouped():
			dg.Attempts = st.Attempt
			m.fail(&dg.Diagnosis, cid, dg.NoRetry)
			return
		case dg.NewPort && portRetries < maxPortRetries:
			portRetries++
			skip[st.Port] = true
		case dg.NoRetry || st.Attempt > len(retryDelays):
			dg.Attempts = st.Attempt
			m.fail(&dg.Diagnosis, cid, dg.NoRetry)
			return
		default:
			wait = retryDelays[st.Attempt-1]
		}
		dg.Attempts = st.Attempt
		m.mu.Lock()
		m.diag = &dg.Diagnosis
		m.mu.Unlock()
		if err := m.a.st.updateMember(m.key, func(s *memberState) {
			s.Attempt, s.Ready, s.Diagnosis = st.Attempt+1, false, &dg.Diagnosis
		}); err != nil {
			slog.Error("保存成员状态失败", "err", err)
		}
		m.set(wire.MemberStarting, dg.Phase, 0, fmt.Sprintf("上一次失败：%s。%s后重试", dg.Title, humanWait(wait)))
		if m.sleep(wait) != nil {
			return
		}
	}
}

func humanWait(d time.Duration) string {
	if d == 0 {
		return "换端口"
	}
	return fmt.Sprintf(" %d 秒", int(d.Seconds()))
}

func failedPhase(d *api.Diagnosis) api.Phase {
	if d == nil {
		return ""
	}
	return d.Phase
}

// fail 进入最终失败。容器停掉但保留，方便查看日志；控制面收到后会把它从清单里去掉。
func (m *member) fail(d *api.Diagnosis, container string, noRetry bool) {
	if container != "" {
		grace := stopGrace
		c, cancel := context.WithTimeout(context.Background(), time.Duration(grace)*time.Second+dockerSlow)
		if _, err := m.a.dk.c.ContainerStop(c, container, client.ContainerStopOptions{Timeout: &grace}); err != nil && !errdefs.IsNotFound(err) && !errdefs.IsNotModified(err) {
			slog.Error("停止失败的容器时出错", "err", err)
		}
		cancel()
	}
	if err := m.a.st.updateMember(m.key, func(s *memberState) {
		s.Failed, s.NoRetry, s.Ready, s.Diagnosis, s.Message = true, noRetry, false, d, d.Title
	}); err != nil {
		slog.Error("保存成员状态失败", "err", err)
	}
	m.mu.Lock()
	m.diag = d
	m.mu.Unlock()
	m.set(wire.MemberFailed, d.Phase, 0, d.Title)
}

func (m *member) sleep(d time.Duration) error {
	select {
	case <-m.ctx.Done():
		return m.ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (m *member) releaseModel() {
	m.mu.Lock()
	ids := m.held
	m.held = nil
	m.mu.Unlock()
	for _, id := range ids {
		m.a.models.release(id)
	}
}

// diagnose 把失败归类。
func (m *member) diagnose(f *failure) catalog.Diagnosed {
	for i := range f.lines {
		f.lines[i] = m.a.redact(f.lines[i])
	}
	if f.diag != nil {
		d := catalog.Diagnosed{Diagnosis: *f.diag, NoRetry: f.noRetry, NewPort: f.newPort}
		d.Phase, d.At = f.phase, time.Now()
		return d
	}
	d := catalog.Diagnose(*m.a.rules.Load(), f.source, f.phase, f.lines)
	d.NoRetry, d.NewPort = d.NoRetry || f.noRetry, d.NewPort || f.newPort
	d.ExitCode, d.At = f.exit, time.Now()
	if b := m.spec.Resources.MemoryBudget; b != "" && d.Code == "oom" {
		// 共享一张卡的部署不能加卡，要改的是预算。
		d.Advice = "调大显存预算（现在是 " + b + "），调小额外显存，或减小最大上下文长度（vLLM 是 --max-model-len，SGLang 是 --context-length）。"
		d.Suggestion = api.Suggestion{}
	}
	return d
}

// stallWatch 判断引擎是否卡死：有运行中的请求，但已生成的 token 数长时间不增长。
type stallWatch struct {
	tokens  float64
	running float64
	moved   time.Time
}

// observe 记录一次抓取的结果；ok 为假表示抓取失败，沿用上一次的请求数。返回已经多久没有进展。
func (w *stallWatch) observe(now time.Time, ok bool, running, tokens float64) time.Duration {
	if ok {
		if running == 0 || tokens != w.tokens || w.running == 0 {
			w.moved = now
		}
		w.running, w.tokens = running, tokens
	}
	if w.moved.IsZero() || w.running == 0 {
		w.moved = now
	}
	return now.Sub(w.moved)
}

func (m *member) stallLimit() time.Duration {
	if d, err := time.ParseDuration(m.spec.StallTimeout); err == nil && d > 0 {
		return d
	}
	return defaultStall
}

// observeMetrics 由指标采集调用。
func (m *member) observeMetrics(ok bool, v map[string]float64) {
	if m.engine.Metrics == nil || m.engine.Metrics.Map[catalog.MetricGenerated] == "" || m.engine.Metrics.Map[catalog.MetricRunning] == "" {
		return
	}
	limit := m.stallLimit()
	m.mu.Lock()
	idle := m.stall.observe(time.Now(), ok, v[catalog.MetricRunning], v[catalog.MetricGenerated])
	running, stalled := m.state == wire.MemberRunning, m.state == wire.MemberStalled
	n, id := m.stall.running, m.container
	m.mu.Unlock()
	switch {
	case running && idle >= limit:
		msg := fmt.Sprintf("有 %.0f 个请求在运行，但 %d 秒没有生成新的 token", n, int(idle.Seconds()))
		// 先上报，让网关尽快摘除；日志随后补上。
		m.set(wire.MemberStalled, "", 0, msg)
		m.a.event(api.LevelCritical, m.object(), "ReplicaStalled", m.title()+" 卡死："+msg)
		go func() {
			lines := m.a.dk.tailLogs(m.ctx, id, 200)
			for i := range lines {
				lines[i] = m.a.redact(lines[i])
			}
			m.mu.Lock()
			m.diag = &api.Diagnosis{Code: "stalled", Title: "副本卡死", Advice: "平台会停掉它并换卡重启。反复出现时，请查看下面的日志，并检查加速卡之间的通信。", Log: lines, Matched: lastN(lines, 5), At: time.Now()}
			m.mu.Unlock()
			m.a.statusChanged()
		}()
	case stalled && idle == 0:
		m.mu.Lock()
		m.diag = nil
		m.mu.Unlock()
		m.set(wire.MemberRunning, "", 1, "")
		m.a.event(api.LevelGood, m.object(), "ReplicaRecovered", m.title()+" 恢复输出")
	}
}
