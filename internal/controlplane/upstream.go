// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/recipes"
	"github.com/yaibest/yaihub/internal/store"
)

// 官方配方每天更新一次。各个平台错开时间，请求也分散开，不给对方添麻烦。
const (
	recipesEvery = 24 * time.Hour
	recipesRetry = time.Hour
	recipesSlow  = 2.0  // 自动更新时每秒几个请求
	recipesFast  = 10.0 // 用户点了立即更新时
)

// bundled 是安装包里的快照，按仓库名建好索引。
var bundled = sync.OnceValues(func() (*snapshot, error) {
	b, err := recipes.ReadBundle(catalogdata.Upstream)
	if err != nil {
		return nil, fmt.Errorf("安装包里的官方配方快照损坏：%w", err)
	}
	out := &snapshot{Bundle: b, repos: map[string][]*recipes.Recipe{}}
	for _, e := range b.Recipes {
		r, err := recipes.Parse(e.Data)
		if err != nil {
			return nil, fmt.Errorf("安装包里 %s 的官方配方损坏：%w", e.ID, err)
		}
		for _, repo := range r.Repos() {
			out.repos[repo] = append(out.repos[repo], r)
		}
	}
	return out, nil
})

type snapshot struct {
	*recipes.Bundle
	repos map[string][]*recipes.Recipe
}

// upstreamState 是数据库里那一份的情况。
type upstreamState struct {
	Source    string
	Hardware  map[string]recipes.Profile
	UpdatedAt *time.Time
	CheckedAt *time.Time
	Changed   int
	Problem   string
}

func (s *Server) upstreamState(ctx context.Context, q store.Querier) (upstreamState, error) {
	var st upstreamState
	err := q.QueryRow(ctx, `SELECT source, hardware, updated_at, checked_at, changed, problem FROM upstream_state`).
		Scan(&st.Source, &st.Hardware, &st.UpdatedAt, &st.CheckedAt, &st.Changed, &st.Problem)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return st, err
}

// stored 判断用数据库里的，还是安装包里的快照：哪个新用哪个。
func (st *upstreamState) stored(b *snapshot) bool {
	return st.UpdatedAt != nil && !st.UpdatedAt.Before(b.Taken)
}

// upstreamRecipes 找出管某个仓库的官方配方，专门为它写的排在前面。只查本地，不联网。
func (s *Server) upstreamRecipes(ctx context.Context, repo string) (found []*recipes.Recipe, hardware map[string]recipes.Profile, err error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	snap, err := bundled()
	if err != nil {
		return nil, nil, err
	}
	st, err := s.upstreamState(ctx, s.db)
	if err != nil {
		return nil, nil, err
	}
	hardware = snap.Hardware
	if st.stored(snap) {
		hardware = st.Hardware
		rows, err := s.db.Query(ctx, `SELECT data FROM upstream_recipes WHERE repos @> ARRAY[$1::text] ORDER BY id`, repo)
		if err != nil {
			return nil, nil, err
		}
		all, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return nil, nil, err
		}
		for _, b := range all {
			r, err := recipes.Parse(b)
			if err != nil {
				return nil, nil, err
			}
			found = append(found, r)
		}
	} else {
		found = slices.Clone(snap.repos[repo])
	}
	slices.SortStableFunc(found, func(a, b *recipes.Recipe) int {
		return cmp.Compare(own(b, repo), own(a, repo))
	})
	return found, hardware, nil
}

func own(r *recipes.Recipe, repo string) int {
	if strings.EqualFold(r.ID, repo) {
		return 1
	}
	return 0
}

func (s *Server) recipesURL() string {
	return cmp.Or(strings.TrimRight(s.globalSettings().RecipesUrl, "/"), recipes.OfficialURL)
}

// recipesLoop 每天更新一次官方配方。只由主实例运行。
func (s *Server) recipesLoop(ctx context.Context) {
	start := time.Now().Add(2*time.Minute + rand.N(28*time.Minute)) //nolint:gosec // 只用来错开时间
	extra := rand.N(2 * time.Hour)                                  //nolint:gosec // 同上
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		speed := recipesSlow
		select {
		case <-ctx.Done():
			return
		case <-s.recipesKick:
			speed = s.recipesFast
		case <-t.C:
			if s.globalSettings().RecipesOff || time.Now().Before(start) {
				continue
			}
			st, err := s.upstreamState(ctx, s.db)
			if err != nil {
				continue
			}
			wait := recipesEvery + extra
			if st.Problem != "" {
				wait = recipesRetry
			}
			if st.CheckedAt != nil && time.Since(*st.CheckedAt) < wait {
				continue
			}
		}
		s.recipesBusy.Store(true)
		if err := s.refreshRecipes(ctx, speed); err != nil && ctx.Err() == nil {
			slog.Warn("更新官方配方失败，继续用上一次的", "err", err)
		}
		s.recipesBusy.Store(false)
	}
}

// refreshRecipes 更新全部官方配方。失败时原来的内容不动，原因记下来给用户看。
func (s *Server) refreshRecipes(ctx context.Context, speed float64) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	snap, err := bundled()
	if err != nil {
		return err
	}
	from := s.recipesURL()
	st, err := s.upstreamState(ctx, s.db)
	if err != nil {
		return err
	}
	if !st.stored(snap) { // 从快照开始，没变的就不用再下载
		if err := s.storeRecipes(ctx, snap.Recipes, nil); err != nil {
			return err
		}
	}
	tags, have := map[string]string{}, 0
	rows, err := s.db.Query(ctx, `SELECT id, etag FROM upstream_recipes`)
	if err != nil {
		return err
	}
	var id, tag string
	if _, err := pgx.ForEachRow(rows, []any{&id, &tag}, func() error {
		tags[id] = tag
		have++
		return nil
	}); err != nil {
		return err
	}
	res, err := (&recipes.Fetcher{Client: s.hub, Base: from, Rate: speed}).Fetch(ctx, tags)
	if err != nil {
		if ctx.Err() == nil {
			_, _ = s.db.Exec(ctx, `INSERT INTO upstream_state (source, checked_at, problem) VALUES ($1, now(), $2)
				ON CONFLICT (one) DO UPDATE SET checked_at=now(), problem=excluded.problem`, from, err.Error())
		}
		return err
	}
	keep := res.IDs
	var problems []string
	if len(res.IDs)*2 < have { // 多半是对方出了问题，不跟着删
		keep = nil
		problems = append(problems, fmt.Sprintf("官方清单从 %d 份变成了 %d 份，没有删除本地的", have, len(res.IDs)))
	}
	if n := len(res.Failed); n > 0 {
		ids := slices.Sorted(func(yield func(string) bool) {
			for id := range res.Failed {
				if !yield(id) {
					return
				}
			}
		})
		problems = append(problems, fmt.Sprintf("%d 份没有更新成，继续用上一次的，例如 %s：%v", n, ids[0], res.Failed[ids[0]]))
	}
	if res.Stopped != nil {
		problems = append(problems, "没有取完："+res.Stopped.Error())
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := storeRecipes(ctx, tx, res.Changed, keep); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO upstream_state (source, hardware, updated_at, checked_at, changed, problem) VALUES ($1,$2,now(),now(),$3,$4)
			ON CONFLICT (one) DO UPDATE SET source=excluded.source, hardware=excluded.hardware, updated_at=now(), checked_at=now(), changed=excluded.changed, problem=excluded.problem`,
			from, store.JSON(res.Hardware), len(res.Changed), strings.Join(problems, "；"))
		return err
	})
}

func (s *Server) storeRecipes(ctx context.Context, es []recipes.Entry, keep []string) error {
	return s.db.Tx(ctx, func(tx pgx.Tx) error { return storeRecipes(ctx, tx, es, keep) })
}

// storeRecipes 写入新的和改过的；keep 不为空时，删掉不在里面的。
func storeRecipes(ctx context.Context, tx pgx.Tx, es []recipes.Entry, keep []string) error {
	b := &pgx.Batch{}
	for _, e := range es {
		r, err := recipes.Parse(e.Data)
		if err != nil {
			return err
		}
		b.Queue(`INSERT INTO upstream_recipes (id, repos, etag, data) VALUES ($1,$2,$3,$4) ON CONFLICT (id) DO UPDATE SET repos=excluded.repos, etag=excluded.etag, data=excluded.data`, e.ID, r.Repos(), e.ETag, []byte(e.Data))
	}
	if len(keep) > 0 {
		b.Queue(`DELETE FROM upstream_recipes WHERE NOT id=ANY($1)`, keep)
	}
	return tx.SendBatch(ctx, b).Close()
}

func (s *Server) upstreamView(ctx context.Context) (api.UpstreamRecipes, error) {
	snap, err := bundled()
	if err != nil {
		return api.UpstreamRecipes{}, err
	}
	st, err := s.upstreamState(ctx, s.db)
	if err != nil {
		return api.UpstreamRecipes{}, err
	}
	out := api.UpstreamRecipes{Enabled: !s.globalSettings().RecipesOff, Source: s.recipesURL(), Problem: st.Problem, Refreshing: s.recipesBusy.Load() || len(s.recipesKick) > 0}
	if st.CheckedAt != nil {
		out.CheckedAt = *st.CheckedAt
	}
	if !st.stored(snap) {
		out.Snapshot, out.Count, out.UpdatedAt = true, len(snap.Recipes), snap.Taken
		return out, nil
	}
	out.UpdatedAt, out.Changed = *st.UpdatedAt, st.Changed
	err = s.db.QueryRow(ctx, `SELECT count(*) FROM upstream_recipes`).Scan(&out.Count)
	return out, err
}

// GetUpstreamRecipes 返回官方配方的更新情况。
func (s *Server) GetUpstreamRecipes(w http.ResponseWriter, r *http.Request) {
	out, err := s.upstreamView(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

// RefreshUpstreamRecipes 让后台马上更新一次。
func (s *Server) RefreshUpstreamRecipes(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.UpstreamRecipes, error) {
		auditOf(r.Context()).object = "recipes"
		if s.globalSettings().RecipesOff {
			return api.UpstreamRecipes{}, invalid("已经关掉联网更新官方配方，请先在设置里打开")
		}
		if !s.recipesBusy.Load() {
			select {
			case s.recipesKick <- struct{}{}:
			default:
			}
		}
		return s.upstreamView(r.Context())
	}()
	reply(w, r, http.StatusAccepted, out, err)
}

// maxRecipesFile 是上传的官方配方快照的上限；现在一份约 0.2 MB。
const maxRecipesFile = 16 << 20

// ImportUpstreamRecipes 用文件整份换掉官方配方，给没有外网的环境用。比现在旧的不要。
func (s *Server) ImportUpstreamRecipes(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.UpstreamRecipes, error) {
		var none api.UpstreamRecipes
		ctx := r.Context()
		auditOf(ctx).object = "recipes"
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecipesFile))
		if err != nil {
			return none, invalid("读取上传内容失败：%v。文件最大 %d MB", err, maxRecipesFile>>20)
		}
		b, err := recipes.ReadBundle(data)
		if err != nil || len(b.Recipes) == 0 || b.Taken.IsZero() {
			return none, invalid("这不是官方配方的快照；请在能上外网的机器上用 yaihub catalog download 生成")
		}
		ids := make([]string, 0, len(b.Recipes))
		for _, e := range b.Recipes {
			if _, err := recipes.Parse(e.Data); err != nil {
				return none, invalid("%s 的配方读不懂，没有导入：%v", e.ID, err)
			}
			ids = append(ids, e.ID)
		}
		now, err := s.upstreamView(ctx)
		if err != nil {
			return none, err
		}
		if b.Taken.Before(now.UpdatedAt) {
			return none, invalid("这份快照是 %s 取的，比现在用的（%s）旧，没有导入", b.Taken.Format(time.DateTime), now.UpdatedAt.Format(time.DateTime))
		}
		if err := s.locked(ctx, func(tx pgx.Tx) error {
			if err := storeRecipes(ctx, tx, b.Recipes, ids); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO upstream_state (source, hardware, updated_at, changed, problem) VALUES ($1,$2,$3,0,'')
				ON CONFLICT (one) DO UPDATE SET source=excluded.source, hardware=excluded.hardware, updated_at=excluded.updated_at, changed=0, problem=''`,
				b.Source, store.JSON(b.Hardware), b.Taken)
			return err
		}); err != nil {
			return none, err
		}
		auditOf(ctx).detail = fmt.Sprintf("导入 %d 份，取自 %s", len(ids), b.Taken.Format(time.DateTime))
		return s.upstreamView(ctx)
	}()
	reply(w, r, http.StatusOK, out, err)
}
