// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
)

// 目录不发版也能更新，见 docs/design/03-engines.md#更新目录。

const (
	catalogEvery = 24 * time.Hour
	catalogRetry = time.Hour
	maxCatalog   = 4 << 20
)

// catalogSet 是正在用的目录：安装包自带的，或更新来的，哪个新用哪个。
type catalogSet struct {
	released time.Time
	updated  bool // 是更新来的
	files    catalog.Files
	recipes  []catalog.Recipe
	tools    []bench.Tool
}

// readCatalog 逐份解析，有一份读不懂就整份不要。
func readCatalog(files catalog.Files, released time.Time, updated bool) (*catalogSet, error) {
	c := &catalogSet{released: released, updated: updated, files: files}
	var err error
	if c.recipes, err = files.Recipes(); err != nil {
		return nil, err
	}
	if c.tools, err = bench.Tools(files); err != nil {
		return nil, err
	}
	if _, err = files.Rules(); err != nil { // 诊断在节点上做，这里只检查
		return nil, err
	}
	if _, err = files.Engines(); err != nil {
		return nil, err
	}
	return c, nil
}

// loadCatalog 决定用哪一份目录。启动时、接任主控制面时调用。
func (s *Server) loadCatalog(ctx context.Context) error {
	built, err := catalog.Released()
	if err != nil {
		return err
	}
	set, err := readCatalog(catalog.Builtin(), built, false)
	if err != nil {
		return err
	}
	var at *time.Time
	var files catalog.Files
	switch err := s.db.QueryRow(ctx, `SELECT released, files FROM catalog_state`).Scan(&at, &files); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	case at != nil && !at.Before(built):
		fresh, err := readCatalog(set.files.Over(files), *at, true)
		if err != nil { // 退回旧的程序版本时，可能读不懂新目录
			slog.Warn("更新来的目录读不懂，改用安装包自带的", "err", err)
			break
		}
		set = fresh
	}
	s.catalog.Store(set)
	return nil
}

// seedEngines 写入安装包自带的引擎版本。已有修订保存了自己的快照，不受影响。
// 用的是更新来的目录时，只补还没有的，不用旧内容盖掉更新过的。
func (s *Server) seedEngines(ctx context.Context) error {
	es, err := catalog.Builtin().Engines()
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		for _, e := range es {
			if s.catalog.Load().updated {
				if _, err := getEngineVersion(ctx, tx, e.Spec.Engine, e.Spec.Name); err == nil {
					continue
				}
			}
			if err := putEngineVersion(ctx, tx, e.Spec, e.YAML, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// catalogDiff 是一份新目录和现在的差别。
type catalogDiff struct {
	set     *catalogSet
	files   catalog.Files
	engines []catalog.EngineFile // 要写入的引擎版本
	changes []string             // 会生效的改动
	skipped []string             // 不会生效的，和原因
}

func (d *catalogDiff) all() []string { return append(slices.Clone(d.changes), d.skipped...) }

func (s *Server) diffCatalog(ctx context.Context, p *catalog.Payload) (*catalogDiff, error) {
	now := s.catalog.Load()
	known := catalog.Files{}
	d := &catalogDiff{}
	for _, dir := range catalog.Dirs {
		for k, v := range p.Files.In(dir.Name) {
			known[k] = v
		}
	}
	for k := range p.Files {
		if _, ok := known[k]; !ok {
			d.skipped = append(d.skipped, "跳过 "+k+"：这个版本的平台不认识")
		}
	}
	slices.Sort(d.skipped)
	set, err := readCatalog(now.files.Over(known), p.Released, true)
	if err != nil {
		return nil, invalid("目录里有平台读不懂的内容，可能要先升级平台：%v", err)
	}
	d.set, d.files = set, known
	es, err := known.Engines()
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		id := e.Spec.Engine + " " + e.Spec.Name
		switch old, err := getEngineVersion(ctx, s.db, e.Spec.Engine, e.Spec.Name); {
		case err != nil:
			d.changes = append(d.changes, "新增引擎版本 "+id+"，镜像 "+e.Spec.Image)
		case old.YAML == e.YAML:
			continue
		case !old.Builtin:
			d.skipped = append(d.skipped, "跳过引擎版本 "+id+"：已有同名的自定义版本")
			continue
		default:
			d.changes = append(d.changes, "更新引擎版本 "+id+"："+changeSummary(diffFields(old.Spec, *e.Spec)))
		}
		d.engines = append(d.engines, e)
	}
	for _, dir := range catalog.Dirs[1:] {
		if len(known.In(dir.Name)) == 0 {
			continue
		}
		if text := diffNamed(now.named(dir.Name), set.named(dir.Name)); text != "" {
			d.changes = append(d.changes, dir.Title+"："+text)
		}
	}
	return d, nil
}

// named 把某一类列成“名字、内容”，用来比较。
func (c *catalogSet) named(dir string) (out [][2]string) {
	add := func(name string, v any) {
		b, _ := json.Marshal(v)
		out = append(out, [2]string{name, string(b)})
	}
	switch dir {
	case catalog.DirRecipes:
		for _, r := range c.recipes {
			add(r.Title, r.Recipe)
		}
	case catalog.DirDiagnosis:
		rules, _ := c.files.Rules() // 读进来时检查过
		for _, r := range rules {
			add(r.Title, r)
		}
	case catalog.DirBenchmarks:
		for _, t := range c.tools {
			add(cmp.Or(t.Title, t.Name)+" "+t.Version, t)
		}
	}
	return out
}

// diffNamed 列出新增、改过、去掉的；同名的按出现的次序对应。
func diffNamed(old, fresh [][2]string) string {
	left := map[string][]string{}
	for _, x := range old {
		left[x[0]] = append(left[x[0]], x[1])
	}
	var added, changed, removed []string
	for _, x := range fresh {
		switch was := left[x[0]]; {
		case len(was) == 0:
			added = append(added, x[0])
		default:
			if was[0] != x[1] {
				changed = append(changed, x[0])
			}
			left[x[0]] = was[1:]
		}
	}
	for _, x := range old {
		if n := len(left[x[0]]); n > 0 {
			removed = append(removed, x[0])
			left[x[0]] = left[x[0]][1:]
		}
	}
	var out []string
	for _, p := range []struct {
		title string
		names []string
	}{{"新增 ", added}, {"修改 ", changed}, {"去掉 ", removed}} {
		if len(p.names) > 0 {
			out = append(out, p.title+strings.Join(p.names, "、"))
		}
	}
	if len(out) == 0 && !slices.Equal(old, fresh) {
		return "调整了先后顺序，排在前面的先匹配"
	}
	return strings.Join(out, "；")
}

func (s *Server) catalogKey() (ed25519.PublicKey, error) {
	text := s.globalSettings().CatalogPublicKey
	if text == "" {
		return nil, invalid("设置里没有填核对目录签名的公钥")
	}
	pub, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, invalid("设置里的签名公钥不合法")
	}
	return pub, nil
}

// fetchCatalog 取远程目录的原文。
func (s *Server) fetchCatalog(ctx context.Context) ([]byte, error) {
	at := s.globalSettings().CatalogUrl
	if at == "" {
		return nil, invalid("远程目录没有开启；请在设置里填写目录地址和签名公钥，或用文件导入")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at, nil)
	if err != nil {
		return nil, invalid("目录地址不合法：%v", err)
	}
	resp, err := s.hub.Do(req)
	if err != nil {
		return nil, invalid("读取远程目录失败：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, invalid("读取远程目录失败：HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalog+1))
	if err != nil {
		return nil, invalid("读取远程目录失败：%v", err)
	}
	if len(b) > maxCatalog {
		return nil, invalid("远程目录超过 %d MiB，已拒绝", maxCatalog>>20)
	}
	return b, nil
}

// openCatalog 核对签名并读出内容。
func (s *Server) openCatalog(data []byte) (*catalog.Payload, error) {
	pub, err := s.catalogKey()
	if err != nil {
		return nil, err
	}
	p, err := catalog.Open(data, pub)
	if err != nil {
		return nil, invalid("%v", err)
	}
	return p, nil
}

// RefreshEngines 用签名过的目录更新。第一次调用只返回差别，带上摘要再调用一次才生效。
func (s *Server) RefreshEngines(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.CatalogRefreshResult, error) {
		out := api.CatalogRefreshResult{Changes: []string{}}
		var in api.CatalogRefresh
		if err := readJSON(w, r, &in); err != nil {
			return out, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "catalog"
		data := []byte(in.Catalog)
		if in.Catalog == "" {
			var err error
			if data, err = s.fetchCatalog(ctx); err != nil {
				return out, err
			}
		}
		p, err := s.openCatalog(data)
		if err != nil {
			return out, err
		}
		out.Digest, out.Released = p.Files.Hash(), p.Released
		// 签名不会过期，所以旧目录也能通过核对。不接受比现在旧的，免得有人用它换回有问题的版本。
		if now := s.catalog.Load().released; p.Released.Before(now) {
			if in.Catalog == "" && in.Confirm == "" {
				return out, nil
			}
			return out, invalid("这份目录是 %s 发布的，比现在用的（%s）旧，已拒绝", p.Released.Format(time.DateTime), now.Format(time.DateTime))
		}
		d, err := s.diffCatalog(ctx, p)
		if err != nil {
			return out, err
		}
		out.Changes = append(out.Changes, d.all()...)
		if in.Confirm == "" {
			return out, nil
		}
		if in.Confirm != out.Digest {
			return out, confirmRequired("目录在你确认之后又变了，请重新查看差别")
		}
		if err := s.applyCatalog(ctx, p, d); err != nil {
			return out, err
		}
		out.Applied = true
		auditOf(ctx).detail = strings.Join(out.Changes, "；")
		s.emit(ctx, api.LevelInfo, "catalog", "CatalogRefreshed", fmt.Sprintf("更新了目录，有 %d 处改动；已有的部署不受影响", len(d.changes)))
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) applyCatalog(ctx context.Context, p *catalog.Payload, d *catalogDiff) error {
	err := s.locked(ctx, func(tx pgx.Tx) error {
		for _, e := range d.engines {
			if err := putEngineVersion(ctx, tx, e.Spec, e.YAML, true); err != nil {
				return err
			}
		}
		// 这次没有的几类，沿用上次更新来的。
		keep := catalog.Files{}
		if now := s.catalog.Load(); now.updated {
			keep = now.files
		}
		_, err := tx.Exec(ctx, `INSERT INTO catalog_state (released, files, applied_at) VALUES ($1,$2,now())
			ON CONFLICT (one) DO UPDATE SET released=excluded.released, files=excluded.files, applied_at=now(), changes='{}', problem=''`, p.Released, store.JSON(keep.Over(d.files)))
		return err
	})
	if err != nil {
		return err
	}
	s.catalog.Store(d.set)
	s.wake() // 诊断规则要发给节点
	return nil
}

// catalogLoop 每天看一次远程目录有没有新内容，只记下来，不生效。只由主实例运行。
func (s *Server) catalogLoop(ctx context.Context) {
	next := time.Now().Add(time.Minute + rand.N(9*time.Minute)) //nolint:gosec // 只用来错开时间
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if s.globalSettings().CatalogUrl == "" || time.Now().Before(next) {
			continue
		}
		next = time.Now().Add(catalogEvery)
		if err := s.checkCatalog(ctx); err != nil && ctx.Err() == nil {
			next = time.Now().Add(catalogRetry)
			slog.Warn("检查远程目录失败", "err", err)
		}
	}
}

// checkCatalog 检查一次，把结果记下来给用户看。
func (s *Server) checkCatalog(ctx context.Context) error {
	changes, err := func() ([]string, error) {
		data, err := s.fetchCatalog(ctx)
		if err != nil {
			return nil, err
		}
		p, err := s.openCatalog(data)
		if err != nil || p.Released.Before(s.catalog.Load().released) {
			return nil, err
		}
		d, err := s.diffCatalog(ctx, p)
		if err != nil {
			return nil, err
		}
		return d.changes, nil
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if changes == nil {
		changes = []string{}
	}
	_, e := s.db.Exec(ctx, `INSERT INTO catalog_state (checked_at, changes, problem) VALUES (now(), $1, $2)
		ON CONFLICT (one) DO UPDATE SET checked_at=now(), changes=excluded.changes, problem=excluded.problem`, changes, problem)
	return errors.Join(err, e)
}

// GetCatalog 返回目录的情况。
func (s *Server) GetCatalog(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.CatalogStatus, error) {
		set := s.catalog.Load()
		out := api.CatalogStatus{Enabled: s.globalSettings().CatalogUrl != "", Released: set.released, Updated: set.updated, Changes: []string{}}
		var applied, checked *time.Time
		err := s.db.QueryRow(r.Context(), `SELECT applied_at, checked_at, changes, problem FROM catalog_state`).Scan(&applied, &checked, &out.Changes, &out.Problem)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		if applied != nil && set.updated {
			out.AppliedAt = *applied
		}
		if checked != nil {
			out.CheckedAt = *checked
		}
		return out, err
	}()
	reply(w, r, http.StatusOK, out, err)
}

// diagnosis 是要发给节点的诊断规则。用的是安装包自带的时不发，节点用自己带的。
func (c *catalogSet) diagnosis() (released int64, rules []string) {
	if !c.updated {
		return 0, nil
	}
	in := c.files.In(catalog.DirDiagnosis)
	names := make([]string, 0, len(in))
	for k := range in {
		names = append(names, k)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Compare(path.Base(a), path.Base(b)) })
	for _, k := range names {
		rules = append(rules, in[k])
	}
	return c.released.Unix(), rules
}
