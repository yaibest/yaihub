// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/backup"
	"github.com/yaibest/yaihub/internal/cron"
	"github.com/yaibest/yaihub/internal/objstore"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 定时备份见设计 19“定时备份”。只有主控制面做；结果记在数据库里，换主之后由新主接着做。
const (
	backupRetry = 10 * time.Minute // 失败以后多久再试
	backupLimit = 6 * time.Hour
	backupPart  = 5 * time.Minute // 对象存储的一个请求最多用多久
	backupEnd   = ".tar.gz.age"
	backupObj   = "backup"
	maxBackups  = 1000
)

// backupState 是上一次的结果，记在 cluster 里。
type backupState struct {
	At       time.Time `json:"at"` // 上次成功的是什么时候开始做的
	Name     string    `json:"name"`
	Bytes    int64     `json:"bytes"`
	Seconds  float64   `json:"seconds"`
	Note     string    `json:"note"`
	Error    string    `json:"error"`
	FailedAt time.Time `json:"failedAt"`
	Settings int64     `json:"settings"` // 失败时用的是第几版设置；改过就马上再试
}

type backupJob struct {
	running atomic.Bool
	kick    chan struct{}
}

func (s *Server) backupState(ctx context.Context) (st backupState, err error) {
	err = s.db.QueryRow(ctx, `SELECT backup_state FROM cluster`).Scan(&st)
	return st, err
}

// backupTimes 返回最近一次和下一次该备份的时间；没有打开时是零值。
func backupTimes(g *api.GlobalSettings, now time.Time) (last, next time.Time) {
	at, err := time.Parse("15:04", g.Backup.At)
	if err != nil {
		return last, next
	}
	c, err := cron.Parse(fmt.Sprintf("%d %d * * *", at.Minute(), at.Hour()))
	if err != nil {
		return last, next
	}
	now = now.In(wire.Zone(g.TimeZone))
	return c.Prev(now), c.Next(now)
}

// backupDue 判断该不该备份：最近一次到点以后还没有成功过。刚打开时马上备份一次，设置得对不对当场就知道。
func backupDue(g *api.GlobalSettings, st *backupState, now time.Time) bool {
	last, _ := backupTimes(g, now)
	if last.IsZero() || !st.At.Before(last) {
		return false
	}
	return st.FailedAt.Before(last) || st.Settings != g.Version || now.Sub(st.FailedAt) >= backupRetry
}

func (s *Server) backupLoop(ctx context.Context) {
	t := time.NewTicker(10 * s.cfg.Tick)
	defer t.Stop()
	for {
		asked := false
		select {
		case <-ctx.Done():
			return
		case <-s.backup.kick:
			asked = true
		case <-t.C:
		}
		g := s.globalSettings()
		st, err := s.backupState(ctx)
		due := asked || err == nil && backupDue(&g, &st, time.Now())
		if due {
			s.backup.running.Store(true)
			if err == nil {
				err = s.backUp(ctx, &g, &st)
			}
			s.backup.running.Store(false)
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("记录备份的结果失败", "err", err)
		}
	}
}

// backUp 备份一次，记下结果，改 st。
func (s *Server) backUp(ctx context.Context, g *api.GlobalSettings, st *backupState) error {
	start := time.Now()
	c, cancel := context.WithTimeout(ctx, backupLimit)
	defer cancel()
	name, size, note, err := s.writeBackup(c, g, start)
	if ctx.Err() != nil { // 不再是主控制面了，由新的来做
		return ctx.Err()
	}
	last, _ := backupTimes(g, start)
	if err != nil {
		slog.Error("备份失败", "err", err)
		first := st.Error == "" || st.FailedAt.Before(last) // 重试时不再说一遍
		st.Error, st.FailedAt, st.Settings = err.Error(), start, g.Version
		if first {
			again := ""
			if !last.IsZero() {
				again = fmt.Sprintf("。每 %d 分钟再试一次", int(backupRetry.Minutes()))
			}
			s.emit(ctx, api.LevelSerious, backupObj, "BackupFailed", fmt.Sprintf("备份失败：%v%s", err, again))
		}
	} else {
		failed := st.Error != ""
		*st = backupState{At: start, Name: name, Bytes: size, Seconds: time.Since(start).Seconds(), Note: note}
		slog.Info("备份好了", "name", name, "bytes", size, "seconds", st.Seconds)
		if failed {
			s.emit(ctx, api.LevelGood, backupObj, "BackupRecovered", "备份恢复正常，已存为 "+name)
		}
		if err := backup.Done(ctx, s.db); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(ctx, `UPDATE cluster SET backup_state=$1`, store.JSON(st))
	return err
}

type countWriter struct {
	io.Writer
	n int64
}

func (w *countWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.n += int64(n)
	return n, err
}

// writeBackup 加密后边做边存，再删掉多余的旧备份。
// 文件名里有集群纪元号：几套平台存在同一个地方，或者恢复出来一套演练用的，都不会删掉别人的。
func (s *Server) writeBackup(ctx context.Context, g *api.GlobalSettings, now time.Time) (name string, size int64, note string, err error) {
	b := &g.Backup
	to, err := s.backupStore(ctx, b)
	if err != nil {
		return "", 0, "", err
	}
	prefix := fmt.Sprintf("yaihub-%x-", s.epoch.Load())
	name = prefix + now.UTC().Format("20060102T150405Z") + backupEnd
	if err := to.Write(ctx, name, func(w io.Writer) error {
		c := &countWriter{Writer: w}
		defer func() { size = c.n }()
		return backup.Encrypt(c, b.PublicKey, func(w io.Writer) error { return backup.Create(ctx, s.db, s.cfg.DataDir, w) })
	}); err != nil {
		return "", 0, "", err
	}
	if b.Keep > 0 {
		if err := prune(ctx, to, prefix, b.Keep); err != nil {
			note = fmt.Sprintf("备份好了，但旧的没能删掉：%v", err)
			slog.Warn("旧备份没能删掉", "err", err)
		}
	}
	return name, size, note, nil
}

func prune(ctx context.Context, from objstore.Store, prefix string, keep int) error {
	all, err := from.List(ctx, prefix)
	if err != nil {
		return err
	}
	var ours []string // 名字里是时间，按名字排就是按时间排
	for _, n := range all {
		if strings.HasSuffix(n, backupEnd) {
			ours = append(ours, n)
		}
	}
	for _, n := range ours[:max(0, len(ours)-keep)] {
		if err := from.Delete(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// backupStore 打开存放备份的地方。对象存储走平台设置里的代理和内部 CA。
func (s *Server) backupStore(ctx context.Context, b *api.BackupSettings) (objstore.Store, error) {
	k := s.cfg.S3Keys
	if b.AccessSecret != "" {
		_, v, err := s.openSecret(ctx, s.db, b.AccessSecret)
		if err != nil {
			return nil, err
		}
		k = objstore.Keys{Access: b.AccessKey, Secret: v}
	}
	c, err := s.outbound(ctx)
	if err != nil {
		return nil, err
	}
	c.Timeout = backupPart
	return objstore.Open(b.Location, filepath.Join(s.cfg.DataDir, backup.Dir), k, c)
}

func (s *Server) checkBackup(ctx context.Context, b *api.BackupSettings) error {
	for _, p := range []*string{&b.At, &b.PublicKey, &b.Location, &b.AccessKey} {
		*p = strings.TrimSpace(*p)
	}
	if b.Keep < 0 || b.Keep > maxBackups {
		return invalid("保留几份备份要在 0 到 %d 之间；0 表示不自动删除", maxBackups)
	}
	if b.PublicKey != "" {
		if _, err := backup.CheckKey(b.PublicKey); err != nil {
			return invalid("%v", err)
		}
	}
	if (b.AccessKey == "") != (b.AccessSecret == "") {
		return invalid("对象存储的访问密钥和私有密钥要一起填")
	}
	if err := checkSecret(ctx, s.db, b.AccessSecret, api.SecretOpaque); err != nil {
		return err
	}
	if at := b.At; at != "" {
		if _, err := time.Parse("15:04", at); err != nil {
			return invalid("每天几点备份应写成 03:00 这样：%q", at)
		}
		if b.PublicKey == "" {
			return invalid("备份里有主密钥，必须加密：请填公钥，用 yaihub backup key 生成")
		}
	}
	switch dir := b.Location; {
	case dir == "" || strings.HasPrefix(dir, "s3://"):
	case !strings.HasPrefix(dir, "/"):
		return invalid("备份的位置应是 / 开头的目录，或者 s3://桶/前缀?endpoint=https://主机&region=区域")
	default:
		rel, err := filepath.Rel(s.cfg.DataDir, filepath.Clean(dir))
		if err == nil && rel != backup.Dir && !strings.HasPrefix(rel, backup.Dir+"/") && rel != ".." && !strings.HasPrefix(rel, "../") {
			return invalid("备份不能放进控制面的数据目录，那里的内容也要备份。留空就存到其中的 %s，它不算在内", backup.Dir)
		}
	}
	if b.PublicKey != "" { // 对象存储这里只核对写法；连不连得上，保存以后马上备份一次就知道
		if _, err := s.backupStore(ctx, b); err != nil {
			return invalid("不能把备份存到这里：%v", err)
		}
	}
	return nil
}

func (s *Server) backupStatus(ctx context.Context) (api.BackupStatus, error) {
	st, err := s.backupState(ctx)
	if err != nil {
		return api.BackupStatus{}, err
	}
	out := api.BackupStatus{Running: s.backup.running.Load(), LastName: st.Name, LastBytes: st.Bytes, LastSeconds: st.Seconds, Note: st.Note, Error: st.Error}
	if !st.At.IsZero() {
		out.LastAt = &st.At
	}
	if st.Error != "" {
		out.ErrorAt = &st.FailedAt
	}
	g, now := s.globalSettings(), time.Now()
	last, next := backupTimes(&g, now)
	if last.IsZero() {
		return out, nil
	}
	if st.At.Before(last) { // 该做的还没做成
		next = now
		if again := st.FailedAt.Add(backupRetry); st.Settings == g.Version && again.After(now) {
			next = again
		}
	}
	out.NextAt = &next
	return out, nil
}

// GetBackup 返回上一次的结果和下一次的时间。
func (s *Server) GetBackup(w http.ResponseWriter, r *http.Request) {
	out, err := s.backupStatus(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

// RunBackup 马上备份一次。
func (s *Server) RunBackup(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.BackupStatus, error) {
		auditOf(r.Context()).object = backupObj
		if g := s.globalSettings(); g.Backup.PublicKey == "" {
			return api.BackupStatus{}, invalid("请先设置公钥和存放的位置")
		}
		if !s.backup.running.CompareAndSwap(false, true) {
			return api.BackupStatus{}, conflict("正在备份，等它做完")
		}
		select {
		case s.backup.kick <- struct{}{}:
		default:
		}
		return s.backupStatus(r.Context())
	}()
	reply(w, r, http.StatusAccepted, out, err)
}
