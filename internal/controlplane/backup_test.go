// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/backup"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/simnode"
)

func TestBackupDue(t *testing.T) { // 2-K6
	at := func(text string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", text, time.FixedZone("", 8*3600))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	g := &api.GlobalSettings{Version: 7, Backup: api.BackupSettings{At: "03:00"}} // 默认时区是 Asia/Shanghai
	for name, c := range map[string]struct {
		st   backupState
		now  string
		want bool
	}{
		"从来没有备份过，马上做":  {backupState{}, "2026-12-28 10:00", true},
		"今天的做过了":       {backupState{At: at("2026-12-28 03:00")}, "2026-12-29 02:59", false},
		"到点了":          {backupState{At: at("2026-12-28 03:00")}, "2026-12-29 03:00", true},
		"昨天手动做的不算今天的":  {backupState{At: at("2026-12-29 02:50")}, "2026-12-29 03:00", true},
		"停机错过了，回来补做":   {backupState{At: at("2026-12-20 03:00")}, "2026-12-29 09:00", true},
		"刚失败，先等一会儿":    {backupState{At: at("2026-12-28 03:00"), FailedAt: at("2026-12-29 03:00"), Settings: 7}, "2026-12-29 03:09", false},
		"过了 10 分钟再试":   {backupState{At: at("2026-12-28 03:00"), FailedAt: at("2026-12-29 03:00"), Settings: 7}, "2026-12-29 03:10", true},
		"改过设置，马上再试":    {backupState{At: at("2026-12-28 03:00"), FailedAt: at("2026-12-29 03:00"), Settings: 6}, "2026-12-29 03:01", true},
		"昨天一直失败，今天照常做": {backupState{At: at("2026-12-27 03:00"), FailedAt: at("2026-12-29 02:55"), Settings: 7}, "2026-12-29 03:00", true},
	} {
		if got := backupDue(g, &c.st, at(c.now)); got != c.want {
			t.Errorf("%s：%t", name, got)
		}
	}
	if backupDue(&api.GlobalSettings{}, &backupState{}, time.Now()) {
		t.Error("没有打开也要备份")
	}
	if _, next := backupTimes(g, at("2026-12-28 10:00")); !next.Equal(at("2026-12-29 03:00")) {
		t.Error(next)
	}
}

// bucket 是一个只认存、删、列的对象存储。签名和分段上传在 objstore 里测。
type bucket struct {
	mu    sync.Mutex
	files map[string][]byte
	seen  []string // 用过的访问密钥
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seen = append(b.seen, regexp.MustCompile(`Credential=([^/]+)`).FindStringSubmatch(r.Header.Get("Authorization"))[1])
	key := strings.TrimPrefix(r.URL.Path, "/ops/")
	switch r.Method {
	case http.MethodPut:
		b.files[key], _ = io.ReadAll(r.Body)
	case http.MethodDelete:
		delete(b.files, key)
	default:
		_, _ = io.WriteString(w, "<ListBucketResult>")
		for k := range b.files {
			if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
				_, _ = fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", k)
			}
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	}
}

func (b *bucket) names() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for k := range b.files {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (c *cluster) backupStatus() (st api.BackupStatus) {
	c.t.Helper()
	c.admin.ok("GET", "/backup", nil, &st)
	return st
}

// backedUp 等到有一次在 since 之后开始的备份成功。
func (c *cluster) backedUp(since time.Time) (st api.BackupStatus) {
	c.t.Helper()
	eventually(c.t, 20*time.Second, "备份成功", func() bool {
		st = c.backupStatus()
		return st.LastAt != nil && st.LastAt.After(since) && !st.Running
	})
	return st
}

// 存到对象存储，再用它恢复出一套新的控制面：部署、密钥、凭据都能用。没有私钥解不开。
func TestBackupRestoreElsewhere(t *testing.T) { // 2-K6
	t.Parallel()
	private, public, err := backup.NewKey(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := backup.NewKey(time.Now())
	c := newCluster(t, nil)
	c.startGateway()
	c.fakeEngine()
	c.node(simnode.Config{Name: "gpu-01", Devices: 2, Engines: true})
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	c.admin.ok("POST", "/services", api.ServiceInput{Name: "qwen", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 100}}}}, nil)
	key := c.key(api.ApiKeyInput{Name: "app"})
	c.secret("hf", api.SecretToken, "hf-very-secret")
	c.secret("oss", api.SecretOpaque, "s3-private")

	b := &bucket{files: map[string][]byte{"db/yaihub-abc-20200101T000000Z.tar.gz.age": {1}, "db/别人的文件": {2}}}
	srv := httptest.NewTLSServer(b) // 证书不受信任，要靠平台设置里的内部 CA
	defer srv.Close()
	c.trust(srv.Certificate())
	c.settings(func(g *api.GlobalSettings) {
		g.Backup = api.BackupSettings{At: "03:00", Keep: 2, PublicKey: public, Location: "s3://ops/db?region=cn-1&endpoint=" + srv.URL, AccessKey: "AK", AccessSecret: "oss"}
	})
	st := c.backedUp(time.Time{}) // 打开以后马上做一次
	if st.Error != "" || st.Note != "" || st.LastBytes < 1000 || st.NextAt == nil || time.Until(*st.NextAt) > 24*time.Hour {
		t.Errorf("%+v", st)
	}
	if code, _ := c.admin.do("DELETE", "/secrets/oss", nil); code != http.StatusConflict {
		t.Error("正在用的凭据被删掉了", code)
	}
	for range 3 { // 只留最近两份，别的平台的和别的文件不动
		time.Sleep(1100 * time.Millisecond) // 文件名精确到秒
		since := *st.LastAt
		c.admin.ok("POST", "/backup", nil, nil)
		st = c.backedUp(since)
	}
	names := b.names()
	if len(names) != 4 || !slices.Contains(names, "db/别人的文件") || !slices.Contains(names, "db/yaihub-abc-20200101T000000Z.tar.gz.age") || !slices.Contains(names, "db/"+st.LastName) {
		t.Fatal(names)
	}
	if slices.ContainsFunc(b.seen, func(k string) bool { return k != "AK" }) {
		t.Error(b.seen)
	}

	file := b.files["db/"+st.LastName]
	if int64(len(file)) != st.LastBytes || bytes.Contains(file, []byte("hf")) && bytes.Contains(file, []byte("master.key")) {
		t.Error("大小不对，或者没有加密", len(file), st.LastBytes)
	}
	if _, err := backup.Open(bytes.NewReader(file), strings.NewReader(other)); err == nil {
		t.Error("别的私钥也能解开")
	}
	plain, err := backup.Open(bytes.NewReader(file), strings.NewReader(private))
	if err != nil {
		t.Fatal(err)
	}
	url, dir := testdb.URL(t), filepath.Join(t.TempDir(), "restored")
	db, err := store.Open(t.Context(), url, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Restore(t.Context(), db, dir, plain, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), backup.Drill); err != nil {
		t.Fatal(err)
	}
	db.Close()
	before := len(b.names())
	n := newCluster(t, func(cfg *Config) { cfg.DatabaseURL, cfg.DataDir = url, dir })
	n.dir = dir
	n.startGateway()
	if d := n.deployment("demo"); d.Replicas != 1 || d.Spec.Engine != "fake" {
		t.Errorf("%+v", d)
	}
	if _, v, err := n.s.openSecret(t.Context(), n.s.db, "hf"); err != nil || v != "hf-very-secret" {
		t.Error("凭据解不开", err)
	}
	eventually(t, 10*time.Second, "原来的密钥能用", func() bool { return listModels(t, n.gw, key) == http.StatusOK })
	time.Sleep(2 * time.Second)
	var g api.GlobalSettings
	n.admin.ok("GET", "/settings", nil, &g)
	if g.Backup.At != "" || g.Env.CaSecret != "ca" || len(b.names()) != before {
		t.Errorf("演练的那一套还在备份：%+v", g.Backup)
	}
}

// 失败时有事件、总览里有提醒，重试时不重复说；好了也说一声。
func TestBackupFailure(t *testing.T) { // 2-K6
	t.Parallel()
	_, public, _ := backup.NewKey(time.Now())
	c := newCluster(t, nil)
	c.admin.fails(http.StatusBadRequest, "POST", "/backup", nil)
	dir := filepath.Join(t.TempDir(), "backups")
	set := func() {
		c.settings(func(g *api.GlobalSettings) {
			g.Backup = api.BackupSettings{At: "03:00", Keep: 1, PublicKey: public, Location: dir}
		})
	}
	set()
	first := c.backedUp(time.Time{})
	if es, _ := os.ReadDir(dir); len(es) != 1 || es[0].Name() != first.LastName {
		t.Fatal(es)
	}
	events := func(reason string) (out []api.Event) {
		var es []api.Event
		c.admin.ok("GET", "/events?object=backup", nil, &es)
		for _, e := range es {
			if e.Reason == reason {
				out = append(out, e)
			}
		}
		return out
	}
	// 换成一个文件，目录就写不进去了。
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c.admin.ok("POST", "/backup", nil, nil)
		eventually(t, 10*time.Second, "备份失败", func() bool { s := c.backupStatus(); return s.Error != "" && !s.Running })
	}
	if es := events("BackupFailed"); len(es) != 1 || es[0].Level != api.LevelSerious || !strings.Contains(es[0].Message, dir) {
		t.Errorf("%+v", es)
	}
	if st := c.backupStatus(); st.ErrorAt == nil || st.LastName != first.LastName {
		t.Errorf("失败以后也要看得到上次成功的：%+v", st)
	}
	var o api.Overview
	c.admin.ok("GET", "/overview", nil, &o)
	if !slices.ContainsFunc(o.Attention, func(a api.Attention) bool { return a.Object == "backup" && strings.Contains(a.Message, dir) }) {
		t.Errorf("%+v", o.Attention)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	c.admin.ok("POST", "/backup", nil, nil)
	if st := c.backedUp(*first.LastAt); st.Error != "" {
		t.Errorf("%+v", st)
	}
	if es := events("BackupRecovered"); len(es) != 1 {
		t.Errorf("%+v", es)
	}
}

func TestBackupSettings(t *testing.T) { // 2-K6
	t.Parallel()
	private, public, _ := backup.NewKey(time.Now())
	c := newCluster(t, nil)
	c.secret("tok", api.SecretToken, "x")
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	good := t.TempDir()
	for want, b := range map[string]api.BackupSettings{
		"必须加密":          {At: "03:00", Location: good},
		"这是私钥":          {At: "03:00", PublicKey: strings.Split(strings.TrimSpace(private), "\n")[2]},
		"03:00 这样":      {At: "3点", PublicKey: public},
		"/ 开头的目录":       {At: "03:00", PublicKey: public, Location: "backups"},
		"不能放进控制面的数据目录":  {At: "03:00", PublicKey: public, Location: c.dir + "/voices"},
		"不能把备份存到这里":     {At: "03:00", PublicKey: public, Location: "/dev/null/x"},
		"使用对象存储要提供访问密钥": {At: "03:00", PublicKey: public, Location: "s3://ops?endpoint=https://minio"},
		"不认识参数 secret":  {At: "03:00", PublicKey: public, Location: "s3://ops?secret=x"},
		"要一起填":          {At: "03:00", PublicKey: public, Location: "s3://ops", AccessKey: "a"},
		"类型是 token":     {At: "03:00", PublicKey: public, Location: "s3://ops", AccessKey: "a", AccessSecret: "tok"},
		"0 到 1000 之间":   {At: "03:00", PublicKey: public, Keep: -1},
	} {
		g.Backup = b
		code, body := c.admin.do("PUT", "/settings", g)
		if code != http.StatusBadRequest || !strings.Contains(string(body), want) || strings.Contains(string(body), "AGE-SECRET-KEY-1") {
			t.Errorf("%s：%d %s", want, code, body)
		}
	}
	g.Backup = api.BackupSettings{PublicKey: public} // 不定时，只手动做；存到默认的目录
	c.admin.ok("PUT", "/settings", g, nil)
	if st := c.backupStatus(); st.NextAt != nil || st.LastAt != nil {
		t.Errorf("%+v", st)
	}
	c.admin.ok("POST", "/backup", nil, nil)
	st := c.backedUp(time.Time{})
	if _, err := os.Stat(filepath.Join(c.dir, backup.Dir, st.LastName)); err != nil {
		t.Error(err)
	}
}

// 换主之后，新的主控制面接着按时备份。
func TestBackupFailover(t *testing.T) { // 2-K6
	t.Parallel()
	_, public, _ := backup.NewKey(time.Now())
	db, dir, to := testdb.URL(t), t.TempDir(), t.TempDir()
	a := startInstance(t, db, dir)
	waitFor(t, 10*time.Second, "第一个实例成为主", func() bool { return a.s.term() != nil })
	b := startInstance(t, db, dir)
	pw, err := ResetPassword(t.Context(), a.s.db, AdminUser)
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, s: b.s, addr: strings.TrimPrefix(b.url, "https://")}
	c.admin = c.login(AdminUser, pw)
	c.settings(func(g *api.GlobalSettings) {
		g.Backup = api.BackupSettings{At: "03:00", Keep: 7, PublicKey: public, Location: to}
	})
	first := c.backedUp(time.Time{})
	a.stop()
	waitFor(t, 30*time.Second, "备实例接管", func() bool { return b.s.term() != nil })
	time.Sleep(2 * time.Second)
	if st := c.backupStatus(); st.LastName != first.LastName {
		t.Error("没到点又备份了一次", st)
	}
	c.exec(`UPDATE cluster SET backup_state=backup_state || '{"at":"2026-01-01T00:00:00Z"}'`) // 当作过了一天
	c.backedUp(*first.LastAt)
	if es, _ := os.ReadDir(to); len(es) != 2 {
		t.Error(es)
	}
}
