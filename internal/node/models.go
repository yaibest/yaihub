// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	manifestName = "manifest.json"
	taskName     = ".yaihub-task.json" // 有它而没有清单，表示没下载完
	helperHome   = ".helper"           // 下载器的临时目录，放在模型磁盘上
	diskMargin   = 1.1
)

// modelManifest 写在每个完整的缓存目录里。
type modelManifest struct {
	ModelID      string          `json:"modelId"`
	Ref          api.ModelRef    `json:"ref"`
	Mirror       string          `json:"mirror,omitempty"`
	Files        []api.ModelFile `json:"files"`
	DownloadedAt time.Time       `json:"downloadedAt"`
	VerifiedAt   time.Time       `json:"verifiedAt"`
}

func (m *modelManifest) size() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

type cacheEntry struct {
	id       string
	ref      api.ModelRef
	dir      string
	state    api.CacheState
	manifest *modelManifest
	size     int64
	done     int64
	speed    int64
	message  string
	lastUsed time.Time

	shared bool // 文件在共享目录里，本节点只读使用，从不删除

	users int           // 正在使用它的成员数
	task  chan struct{} // 非空表示有下载任务，结束时关闭
	err   error         // 上一次任务的结果
	stop  context.CancelFunc
}

// models 管理本节点的模型缓存。
type models struct {
	dir      string
	compiled string // 编译缓存的目录，删除模型时一起删
	usedLog  string
	h        *helpers
	event    func(level api.Level, object, reason, msg string)
	changed  func()
	// mounted 返回引擎容器正在挂载的主机目录，作为“使用中”的第二道确认。
	mounted func(ctx context.Context) (map[string]bool, error)
	// shared 在共享目录里找一个模型，返回目录和清单；没有时返回空。
	shared func(ctx context.Context, dirs []string, id string, ref api.ModelRef) (string, *modelManifest)

	slots chan struct{}

	mu       sync.Mutex
	entries  map[string]*cacheEntry
	settings api.EnvSettings
	perModel map[string]api.EnvSettings // 模型 → 下载它时用的配置，部署可以指定自己的镜像站
	secrets  map[string]*pb.SecretValue
	gate     map[string]bool // 控制面错峰：模型 → 是否可以开始下载
	wanted   map[string]bool // 固定、热备或清单里需要的模型，不能清理
	pinned   map[string]bool
	standby  map[string]bool
	known    bool // 已收到过清单；之前不知道哪些要保留，不做清理
	reported map[string]bool
}

func newModels(d dirs, h *helpers) (*models, error) {
	m := &models{dir: d.models(), compiled: d.engineCache(), usedLog: d.state("cache-used.json"), h: h, entries: map[string]*cacheEntry{}, slots: make(chan struct{}, 2), gate: map[string]bool{}, wanted: map[string]bool{}, event: func(api.Level, string, string, string) {}, changed: func() {}, mounted: func(context.Context) (map[string]bool, error) { return nil, nil }, shared: func(context.Context, []string, string, api.ModelRef) (string, *modelManifest) { return "", nil }, reported: map[string]bool{}}
	return m, m.scan()
}

// scan 从磁盘重建索引。
func (m *models) scan() error {
	used := map[string]time.Time{}
	if err := readJSON(m.usedLog, &used); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("读取缓存使用记录失败", "err", err)
	}
	return filepath.WalkDir(m.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == helperHome {
				return filepath.SkipDir
			}
			var mf modelManifest
			complete := readJSON(filepath.Join(p, manifestName), &mf) == nil && mf.ModelID != ""
			if !complete && (readJSON(filepath.Join(p, taskName), &mf) != nil || mf.ModelID == "") {
				return nil
			}
			e := &cacheEntry{id: mf.ModelID, ref: mf.Ref, dir: p, state: api.CacheFailed, message: "下载没有完成", lastUsed: used[mf.ModelID]}
			if complete {
				e.state, e.message, e.manifest, e.size = api.CacheComplete, "", &mf, mf.size()
				e.done = e.size
			}
			if e.lastUsed.IsZero() {
				e.lastUsed = mf.DownloadedAt
			}
			m.entries[e.id] = e
			return filepath.SkipDir
		}
		return nil
	})
}

// configure 按最新清单更新配置。
func (m *models) configure(mf *pb.Manifest, s api.EnvSettings) {
	m.mu.Lock()
	m.settings, m.secrets, m.known = s, mf.Secrets, true
	m.perModel = map[string]api.EnvSettings{}
	m.gate, m.wanted, m.pinned, m.standby = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, t := range mf.Models {
		m.gate[t.ModelId], m.wanted[t.ModelId] = t.Go, true
		var own api.EnvSettings
		if len(t.SettingsJson) > 0 && json.Unmarshal(t.SettingsJson, &own) == nil {
			m.perModel[t.ModelId] = own
		}
	}
	for _, id := range mf.PinnedModels {
		m.pinned[id], m.wanted[id] = true, true
	}
	for _, id := range mf.StandbyModels {
		m.standby[id], m.wanted[id] = true, true
	}
	m.mu.Unlock()
	proxy := proxyFor(&s)
	for _, own := range m.perModelSettings() {
		proxy.hosts = append(proxy.hosts, allowedHosts(&own)...)
	}
	m.h.proxy.configure(proxy)
	for _, t := range mf.Models {
		var ref api.ModelRef
		if err := json.Unmarshal(t.ModelJson, &ref); err != nil {
			slog.Error("清单里的模型无法解析", "model", t.ModelId, "err", err)
			continue
		}
		if ref.Source == api.SourceImported {
			continue // 只能由管理员导入
		}
		m.start(t.ModelId, ref)
	}
	m.changed()
}

func (m *models) perModelSettings() []api.EnvSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.perModel))
}

func (m *models) entry(id string, ref api.ModelRef) *cacheEntry {
	e := m.entries[id]
	if e == nil {
		e = &cacheEntry{id: id, ref: ref, dir: filepath.Join(m.dir, wire.ModelDir(ref)), state: api.CacheQueued, lastUsed: time.Now()}
		m.entries[id] = e
	}
	return e
}

// start 保证有一个下载任务在进行；已完整时什么都不做。同一模型只有一个任务。
func (m *models) start(id string, ref api.ModelRef) *cacheEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entry(id, ref)
	if e.state == api.CacheComplete || e.task != nil {
		return e
	}
	e.ref = ref // 令牌的凭据名可能变了
	e.task, e.err, e.state, e.message = make(chan struct{}), nil, api.CacheQueued, ""
	ctx, cancel := context.WithCancel(context.Background())
	e.stop = cancel
	go m.download(ctx, e)
	return e
}

// acquire 准备好模型并标记为使用中，返回主机上的目录。用完必须 release。
func (m *models) acquire(ctx context.Context, id string, ref api.ModelRef, progress func(done, size int64, msg string)) (string, error) {
	m.mu.Lock()
	e := m.entry(id, ref)
	e.users++
	complete := e.state == api.CacheComplete
	m.mu.Unlock()
	ok := false
	defer func() {
		if !ok {
			m.release(id)
		}
	}()
	if ref.Source == api.SourceImported && !complete && !m.adoptShared(ctx, id, ref, m.sharedDirs(id)) {
		return "", fmt.Errorf("模型 %s（版本 %s）还没有导入到这个节点，共享目录里也没有；请先运行 yaihub model import", ref.Id, ref.Revision)
	}
	m.start(id, ref)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		m.mu.Lock()
		state, task, err := e.state, e.task, e.err
		done, size, msg := e.done, e.size, e.message
		if state == api.CacheComplete {
			e.lastUsed, ok = time.Now(), true
			m.saveUsed()
		}
		m.mu.Unlock()
		switch {
		case ok:
			return e.dir, nil
		case task == nil && err != nil:
			return "", err
		case task == nil:
			return "", errors.New("下载任务被取消")
		}
		progress(done, size, msg)
		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-task:
		case <-tick.C:
		}
	}
}

// hold 给接管的容器登记使用，不触发下载。返回是否登记成功，成功的要 release。
func (m *models) hold(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return false
	}
	e.users++
	return true
}

func (m *models) release(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil && e.users > 0 {
		e.users--
		e.lastUsed = time.Now()
		m.saveUsed()
	}
}

// saveUsed 记录最近使用时间，调用方持有锁。
func (m *models) saveUsed() {
	used := map[string]time.Time{}
	for id, e := range m.entries {
		used[id] = e.lastUsed
	}
	if err := writeJSON(m.usedLog, used, 0o600); err != nil {
		slog.Warn("保存缓存使用记录失败", "err", err)
	}
}

func (m *models) set(fn func()) {
	m.mu.Lock()
	fn()
	m.mu.Unlock()
	m.changed()
}

// download 是一个模型的下载任务：等待错峰许可 → 下载并校验 → 写清单。有进展就继续重试。
func (m *models) download(ctx context.Context, e *cacheEntry) {
	err := m.waitTurn(ctx, e)
	if err == nil {
		for fails := 0; ; {
			before := m.verifiedBytes(e)
			err = m.downloadOnce(ctx, e)
			if err == nil || ctx.Err() != nil || errors.Is(err, errAuth) || errors.Is(err, errNoSpace) {
				break
			}
			if m.verifiedBytes(e) > before {
				fails = 0
			} else if fails++; fails >= 3 {
				break
			}
			slog.Warn("下载中断，稍后从断点继续", "model", e.ref.Id, "err", err)
			m.event(api.LevelWarn, "model/"+e.ref.Id, "DownloadInterrupted", fmt.Sprintf("下载中断，正在从断点继续：%v", err))
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(fails+1) * 3 * time.Second):
			}
		}
		<-m.slots
	}
	m.set(func() {
		close(e.task)
		e.task, e.stop, e.speed, e.err = nil, nil, 0, err
		if err != nil {
			e.state, e.message = api.CacheFailed, err.Error()
			if ctx.Err() != nil {
				e.message = "下载已取消"
			}
		}
	})
	if err != nil {
		if ctx.Err() == nil {
			m.event(api.LevelSerious, "model/"+e.ref.Id, "DownloadFailed", err.Error())
		}
		return
	}
	m.event(api.LevelGood, "model/"+e.ref.Id, "ModelReady", fmt.Sprintf("已下载并校验，共 %s", bytesText(e.size)))
}

func (m *models) waitTurn(ctx context.Context, e *cacheEntry) error {
	for {
		m.mu.Lock()
		allowed, listed := m.gate[e.id]
		if !listed {
			allowed = true
		}
		if allowed {
			e.message = "等待本节点的其他下载完成"
		} else {
			e.message = "排队中：其他节点正在下载同一个模型，完成后轮到本节点"
		}
		m.mu.Unlock()
		if allowed {
			select {
			case m.slots <- struct{}{}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
				continue
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (m *models) verifiedBytes(e *cacheEntry) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.done
}

var errNoSpace = errors.New("磁盘空间不足")

func (m *models) downloadOnce(ctx context.Context, e *cacheEntry) error {
	m.mu.Lock()
	s, own := m.perModel[e.id]
	if !own {
		s = m.settings
	}
	src := sourceSettings(&s, e.ref.Source)
	name := e.ref.TokenSecret
	if name == "" {
		name = src.TokenSecret
	}
	token := ""
	if v := m.secrets[name]; v != nil {
		token = v.Value
	}
	m.mu.Unlock()
	if name != "" && token == "" {
		return fmt.Errorf("%w：访问令牌的凭据 %s 不存在", errAuth, name)
	}
	if m.adoptShared(ctx, e.id, e.ref, s.SharedDirs) {
		return nil
	}
	if s.Offline {
		return errors.New("模型下载失败：节点设置了离线运行，本地缓存和共享目录里都没有这个模型；请先导入")
	}
	m.set(func() { e.state, e.message = api.CacheDownloading, "正在查询文件列表" })
	rev, all, err := m.h.list(ctx, e.ref, src.Endpoint, token)
	if err != nil {
		return err
	}
	if rev != "" && e.ref.Source == api.SourceHuggingFace && len(e.ref.Revision) == 40 && rev != e.ref.Revision {
		return fmt.Errorf("模型源返回的版本 %s 与固定的版本 %s 不一致", rev, e.ref.Revision)
	}
	files := selectFiles(all, e.ref.Include, e.ref.Exclude)
	if len(files) == 0 {
		return errors.New("没有符合过滤条件的文件，请检查 include 和 exclude")
	}
	var size int64
	for _, f := range files {
		size += f.Size
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(e.dir, taskName), modelManifest{ModelID: e.id, Ref: e.ref}, 0o644); err != nil {
		return err
	}
	have := dirSize(e.dir)
	need := int64(float64(size)*diskMargin) - have
	if err := m.makeRoom(ctx, need); err != nil {
		return err
	}
	m.set(func() { e.size, e.done, e.message = size, min(have, size), "" })

	byPath := map[string]remoteFile{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	// 边下载边校验：每个文件下载完立即核对，不直接采信下载器的结果。
	type verdict struct {
		file api.ModelFile
		err  error
	}
	vctx, stopVerify := context.WithCancel(ctx)
	defer stopVerify()
	todo, results := make(chan remoteFile, len(files)), make(chan verdict, len(files))
	for range 2 {
		go func() {
			for f := range todo {
				p := filepath.Join(e.dir, filepath.FromSlash(f.Path))
				sum, err := verifyFile(vctx, p, f)
				if err != nil && vctx.Err() == nil {
					_ = os.Remove(p) // 重试时重新下载
				}
				results <- verdict{api.ModelFile{Path: f.Path, Size: f.Size, Sha256: sum}, err}
			}
		}()
	}
	lastAt, lastDone := time.Now(), have
	dctx, cancel := context.WithTimeout(ctx, downloadTimeout(size))
	defer cancel()
	sent := map[string]bool{}
	err = m.h.run(dctx, "download.py", helperTask{Source: string(e.ref.Source), ID: e.ref.Id, Revision: e.ref.Revision, Token: token, Endpoint: src.Endpoint, Dir: e.dir, Files: files}, xetEnv(src.Endpoint), downloadStall, func(msg helperMsg) error {
		switch msg.Type {
		case "file":
			f, ok := byPath[msg.Path]
			if !ok || sent[f.Path] {
				return fmt.Errorf("下载器返回了清单之外的文件 %q", msg.Path)
			}
			sent[f.Path] = true
			todo <- f
		case "progress":
			now := time.Now()
			m.set(func() {
				e.done = min(msg.Done, size)
				if d := now.Sub(lastAt).Seconds(); d > 0 {
					e.speed = max(0, int64(float64(msg.Done-lastDone)/d))
				}
			})
			lastAt, lastDone = now, msg.Done
		}
		return nil
	})
	close(todo)
	if err != nil {
		return err
	}
	m.set(func() { e.state, e.done, e.speed = api.CacheVerifying, size, 0 })
	mf := &modelManifest{ModelID: e.id, Ref: e.ref, Mirror: src.Endpoint, DownloadedAt: time.Now()}
	for range sent {
		v := <-results
		if v.err != nil {
			err = errors.Join(err, v.err)
		}
		mf.Files = append(mf.Files, v.file)
	}
	if err != nil {
		return err
	}
	if len(mf.Files) != len(files) {
		return fmt.Errorf("只下载了 %d 个文件，应为 %d 个", len(mf.Files), len(files))
	}
	if mf.Mirror != "" {
		m.event(api.LevelWarn, "model/"+e.ref.Id, "ModelFromMirror", fmt.Sprintf("模型来自第三方镜像站 %s，只能用镜像站提供的校验值核对，无法证明与官方一致", mf.Mirror))
	}
	return m.finish(e, mf)
}

// finish 写清单，条目从此为“完整”。
func (m *models) finish(e *cacheEntry, mf *modelManifest) error {
	slices.SortFunc(mf.Files, func(a, b api.ModelFile) int { return cmp.Compare(a.Path, b.Path) })
	mf.VerifiedAt = time.Now()
	if err := makeReadable(e.dir); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(e.dir, manifestName), mf, 0o644); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(e.dir, taskName))
	m.set(func() {
		e.manifest, e.state, e.message, e.size, e.done, e.lastUsed = mf, api.CacheComplete, "", mf.size(), mf.size(), time.Now()
		delete(m.reported, e.id)
	})
	return nil
}

// makeReadable 保证引擎容器里的非 root 用户能读。
func makeReadable(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o755) //nolint:gosec // 见上
		}
		if d.Type().IsRegular() {
			return os.Chmod(p, 0o644) //nolint:gosec // 见上
		}
		return nil
	})
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if i, err := d.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return n
}

// use 说明条目为什么不能清理；空闲时返回 idle。调用方持有锁。
func (m *models) use(e *cacheEntry) api.CacheEntryUse {
	switch {
	case e.users > 0:
		return "used"
	case m.pinned[e.id]:
		return "pinned"
	case m.standby[e.id]:
		return "standby"
	}
	return "idle"
}

// makeRoom 保证还能写入 need 字节，不够时先清理。
func (m *models) makeRoom(ctx context.Context, need int64) error {
	_, free, err := diskUsage(m.dir)
	if err != nil {
		return err
	}
	if free >= need {
		return nil
	}
	m.clean(ctx, func(_, free int64) bool { return free >= need })
	if _, free, err = diskUsage(m.dir); err != nil {
		return err
	}
	if free < need {
		return fmt.Errorf("%w：还需要 %s，可用 %s，缺 %s。清理后仍不够，请删除不用的模型或扩容", errNoSpace, bytesText(need), bytesText(free), bytesText(need-free))
	}
	return nil
}

// gc 在磁盘使用超过高水位时清理到低水位。
func (m *models) gc(ctx context.Context) {
	m.mu.Lock()
	high, low := m.settings.CacheHighWatermark, m.settings.CacheLowWatermark
	m.mu.Unlock()
	high, low = watermarks(high, low)
	total, free, err := diskUsage(m.dir)
	if err != nil || total == 0 || (total-free)*100 <= total*int64(high) {
		return
	}
	m.clean(ctx, func(total, free int64) bool { return (total-free)*100 <= total*int64(low) })
}

// clean 按最久未使用的顺序删除空闲条目，直到 enough 成立。
func (m *models) clean(ctx context.Context, enough func(total, free int64) bool) {
	m.mu.Lock()
	if !m.known {
		m.mu.Unlock()
		return
	}
	var idle []*cacheEntry
	for _, e := range m.entries {
		if !e.shared && m.use(e) == "idle" && !m.wanted[e.id] && e.task == nil {
			idle = append(idle, e)
		}
	}
	slices.SortFunc(idle, func(a, b *cacheEntry) int { return a.lastUsed.Compare(b.lastUsed) })
	m.mu.Unlock()
	for _, e := range idle {
		if total, free, err := diskUsage(m.dir); err != nil || enough(total, free) {
			return
		}
		size := e.size
		if err := m.remove(ctx, e.id, false); err != nil {
			slog.Warn("清理缓存失败", "model", e.ref.Id, "err", err)
			continue
		}
		m.event(api.LevelInfo, "model/"+e.ref.Id, "CacheCleaned", fmt.Sprintf("磁盘空间紧张，已清理最久未使用的缓存（%s）", bytesText(size)))
	}
}

// remove 删除一个条目。使用中的任何情况下都不删；固定和热备的只有 force 时才删。
func (m *models) remove(ctx context.Context, id string, force bool) error {
	mounts, err := m.mounted(ctx)
	if err != nil {
		return fmt.Errorf("无法确认是否在使用，不删除：%w", err)
	}
	m.mu.Lock()
	e := m.entries[id]
	if e == nil {
		m.mu.Unlock()
		return nil
	}
	if u := m.use(e); u == "used" || mounts[e.dir] {
		m.mu.Unlock()
		return errors.New("正在被运行中的副本使用，不能删除")
	} else if !force && (u != "idle" || m.wanted[id]) {
		m.mu.Unlock()
		return errors.New("已固定或是热备缓存，不能清理")
	}
	if e.stop != nil {
		e.stop()
	}
	task := e.task
	e.state = api.CacheCleaning
	m.mu.Unlock()
	m.changed()
	if task != nil {
		<-task
	}
	removeEngineCache(m.compiled, id)
	if e.shared {
		m.mu.Lock()
		delete(m.entries, id)
		m.mu.Unlock()
		m.changed()
		return nil
	}
	// 先删清单：中途断电时，留下的目录不会被当成完整的缓存。
	_ = os.Remove(filepath.Join(e.dir, manifestName))
	err = os.RemoveAll(e.dir)
	for p := filepath.Dir(e.dir); p != m.dir && strings.HasPrefix(p, m.dir); p = filepath.Dir(p) {
		if os.Remove(p) != nil { // 只删得掉空目录
			break
		}
	}
	m.mu.Lock()
	if err != nil {
		e.state, e.message = api.CacheFailed, "删除失败："+err.Error()
	} else if e.users == 0 {
		delete(m.entries, id)
	} else {
		e.state, e.manifest = api.CacheQueued, nil
	}
	m.mu.Unlock()
	m.changed()
	return err
}

// verify 重新校验一个完整的条目。
func (m *models) verify(ctx context.Context, id string) error {
	m.mu.Lock()
	e := m.entries[id]
	if e == nil || e.manifest == nil || e.shared {
		m.mu.Unlock()
		return errors.New("本节点没有这个模型的完整缓存")
	}
	mf := *e.manifest
	m.mu.Unlock()
	var errs error
	for _, f := range mf.Files {
		if _, err := verifyFile(ctx, filepath.Join(e.dir, filepath.FromSlash(f.Path)), remoteFile{Path: f.Path, Size: f.Size, SHA256: f.Sha256}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = errors.Join(errs, err)
			_ = os.Remove(filepath.Join(e.dir, filepath.FromSlash(f.Path)))
		}
	}
	if errs != nil {
		_ = os.Remove(filepath.Join(e.dir, manifestName))
		_ = writeJSON(filepath.Join(e.dir, taskName), modelManifest{ModelID: e.id, Ref: e.ref}, 0o644)
		m.set(func() { e.state, e.manifest, e.message = api.CacheCorrupted, nil, errs.Error() })
		m.event(api.LevelSerious, "model/"+e.ref.Id, "CacheCorrupted", "缓存已损坏，坏文件已删除，下次使用时重新下载："+errs.Error())
		return errs
	}
	mf.VerifiedAt = time.Now()
	if err := writeJSON(filepath.Join(e.dir, manifestName), mf, 0o644); err != nil {
		return err
	}
	m.set(func() { e.manifest = &mf })
	return nil
}

// adoptImport 登记一个刚导入好的目录。
func (m *models) adoptImport(id string, ref api.ModelRef) error {
	dir := filepath.Join(m.dir, wire.ModelDir(ref))
	var mf modelManifest
	if err := readJSON(filepath.Join(dir, manifestName), &mf); err != nil {
		return err
	}
	m.mu.Lock()
	e := m.entry(id, ref)
	delete(m.reported, id)
	e.dir, e.manifest, e.state, e.message, e.size, e.done, e.lastUsed = dir, &mf, api.CacheComplete, "", mf.size(), mf.size(), time.Now()
	m.saveUsed()
	m.mu.Unlock()
	m.changed()
	return nil
}

// adoptShared 在共享目录里找模型，找到就直接使用。
func (m *models) adoptShared(ctx context.Context, id string, ref api.ModelRef, dirs []string) bool {
	dir, mf := m.shared(ctx, dirs, id, ref)
	if mf == nil {
		return false
	}
	m.set(func() {
		e := m.entry(id, ref)
		if e.state == api.CacheComplete && !e.shared {
			return // 本地已有完整的一份，优先用它
		}
		e.dir, e.shared, e.manifest, e.state, e.message = dir, true, mf, api.CacheComplete, "使用共享目录 "+dir
		e.size, e.done = mf.size(), mf.size()
	})
	return true
}

// sharedDirs 是查找这个模型时用的共享目录；部署单独设置过时以它为准。
func (m *models) sharedDirs(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.perModel[id]; ok {
		return s.SharedDirs
	}
	return m.settings.SharedDirs
}

// path 返回完整条目的目录。
func (m *models) path(id string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil || e.state != api.CacheComplete {
		return "", false
	}
	return e.dir, true
}

func (m *models) sizeOf(id string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil {
		return e.size
	}
	return 0
}

// report 生成缓存上报；fresh 为真时重新附上全部清单（新连接）。
func (m *models) report(node string, fresh bool) *pb.CacheReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fresh {
		m.reported = map[string]bool{}
	}
	out := []api.CacheEntry{}
	r := &pb.CacheReport{}
	ids := make([]string, 0, len(m.entries))
	for id := range m.entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		e := m.entries[id]
		c := api.CacheEntry{ModelId: id, ModelName: e.ref.Id, Node: node, State: e.state, Use: m.use(e), Pinned: m.pinned[id], SizeBytes: e.size, DoneBytes: e.done, BytesPerSecond: e.speed, Message: e.message, LastUsedAt: e.lastUsed}
		if e.manifest != nil {
			c.VerifiedAt = e.manifest.VerifiedAt
			if !m.reported[id] {
				m.reported[id] = true
				b, _ := json.Marshal(e.manifest.Files)
				r.Manifests = append(r.Manifests, &pb.ModelManifest{ModelId: id, Source: string(e.ref.Source), Name: e.ref.Id, Revision: e.ref.Revision, Mirror: e.manifest.Mirror, FilesJson: b})
			}
		}
		out = append(out, c)
	}
	r.CachesJson, _ = json.Marshal(out)
	return r
}
