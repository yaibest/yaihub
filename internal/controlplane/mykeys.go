// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 个人密钥见设计 17“自助密钥”：人自己建，跟着人失效。应用密钥没有 person，不跟着任何人。
const (
	personalDays    = 90 // 默认有效期
	personalMaxDays = 365
	personalMax     = 5 // 每人在每个项目里最多几把没过期的
	idleDays        = 30
)

// idle 是多少天没登录就暂停个人密钥。
func (s *Server) idle() int { return cmp.Or(s.globalSettings().Identity.IdleDays, idleDays) }

// keyQuery 读出密钥、今天的请求数，和个人密钥暂停的原因。每次都现算，所以人恢复之后密钥马上接着能用，不用另外记状态。
func (s *Server) keyQuery() string {
	return fmt.Sprintf(`SELECT k.*, coalesce((SELECT sum(requests) FROM usage_minutes m WHERE m.key_id=k.id AND m.minute>=date_trunc('day', now(), '%s')),0)::bigint AS today, `+pausedWhen+` AS paused
		FROM api_keys k LEFT JOIN users u ON u.name=k.person`, s.zone(), s.idle()) // 时区名来自时区数据，不会带引号
}

const pausedWhen = `CASE WHEN k.person='' OR k.revoked THEN ''
	WHEN u.name IS NULL OR u.disabled THEN 'disabled'
	WHEN u.lost_reason<>'' THEN 'lost'
	WHEN u.role<>'admin' AND (NOT EXISTS (SELECT 1 FROM project_members x WHERE x.project=k.project AND x.user_name=u.name)
		OR EXISTS (SELECT 1 FROM member_settings x WHERE x.project=k.project AND x.user_name=u.name AND x.disabled)) THEN 'left'
	WHEN coalesce(u.last_login_at, u.created_at) < now()-make_interval(days=>%d) THEN 'idle' ELSE '' END`

// pausedText 是给人看的原因。网关原样告诉调用方，所以要写明怎么恢复。
func (k *apiKey) pausedText(idle int) string {
	switch k.Paused {
	case "":
		return ""
	case "lost":
		return k.Person + " 的企业账号查不到，或者已停用。账号恢复后密钥接着能用"
	case "left":
		return k.Person + " 已经不在项目 " + k.Project + " 里，或者在这个项目里被停用。请找项目管理员"
	case "idle":
		return fmt.Sprintf("%s 超过 %d 天没有登录平台。登录一次控制台，密钥马上恢复", k.Person, idle)
	default:
		return k.Person + " 的账号已停用。请找管理员"
	}
}

// keysOf 列出一个人用过的密钥编号：他的个人密钥（吊销的也算，用量还在），和体验页。
func (s *Server) keysOf(ctx context.Context, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	var ids []string
	err := s.db.QueryRow(ctx, `SELECT coalesce(array_agg(id), '{}') FROM api_keys WHERE person=$1`, name).Scan(&ids)
	return append(ids, wire.PersonKeyID(name)), err
}

func personalExpiry(days int) (time.Time, error) {
	if days == 0 {
		days = personalDays
	}
	if days < 1 || days > personalMaxDays {
		return time.Time{}, invalid("个人密钥的有效期应在 1–%d 天之间", personalMaxDays)
	}
	return time.Now().Add(time.Duration(days) * 24 * time.Hour), nil
}

// roomForKey 锁住这个人再数，同时建几把也不会超。
func roomForKey(ctx context.Context, tx pgx.Tx, person, project string) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE name=$1 FOR UPDATE`, person); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE person=$1 AND project=$2 AND NOT revoked AND expires_at>now()`, person, project).Scan(&n); err != nil {
		return err
	}
	if n >= personalMax {
		return conflict("你在项目 %s 里已经有 %d 把个人密钥，不能再多。请先吊销不用的", project, n)
	}
	return nil
}

// ListMyApiKeys 列出自己的个人密钥。
func (s *Server) ListMyApiKeys(w http.ResponseWriter, r *http.Request) { //nolint:revive // 名字由规范生成
	ks, err := store.Many[apiKey](r.Context(), s.db, s.keyQuery()+` WHERE k.person=$1 AND NOT k.revoked ORDER BY k.created_at DESC`, actor(r.Context()))
	s.replyKeys(w, r, ks, err)
}

func (s *Server) replyKeys(w http.ResponseWriter, r *http.Request, ks []apiKey, err error) {
	var out []api.ApiKey
	if err == nil {
		out, err = s.keyViews(r.Context(), ks)
	}
	reply(w, r, http.StatusOK, out, err)
}

// keyViews 补上每把密钥的已用额度。
func (s *Server) keyViews(ctx context.Context, ks []apiKey) ([]api.ApiKey, error) {
	out, idle := make([]api.ApiKey, len(ks)), s.idle()
	var subjects []string
	for i := range ks {
		if ks[i].Quota != (api.Quota{}) {
			subjects = append(subjects, wire.KeySubject(ks[i].ID))
		}
	}
	used, err := s.spent(ctx, subjects)
	for i := range ks {
		out[i] = ks[i].view(idle)
		out[i].QuotaUsed = s.quotaView(ks[i].Quota, used[wire.KeySubject(ks[i].ID)])
	}
	return out, err
}

// CreateMyApiKey 给自己建一把个人密钥，明文只返回这一次。
func (s *Server) CreateMyApiKey(w http.ResponseWriter, r *http.Request) { //nolint:revive // 名字由规范生成
	out, err := func() (api.ApiKeyCreated, error) {
		var in api.MyApiKeyInput
		if err := readJSON(w, r, &in); err != nil {
			return api.ApiKeyCreated{}, err
		}
		ctx := r.Context()
		if err := checkKey(ctx, s.db, &api.ApiKeyInput{Name: in.Name, Services: in.Services}); err != nil {
			return api.ApiKeyCreated{}, err
		}
		project, err := resolveProject(ctx, s.db, in.Project, "")
		if err == nil {
			err = onlyServicesOf(ctx, s.db, project, in.Services)
		}
		if err != nil {
			return api.ApiKeyCreated{}, err
		}
		if err := checkQuota(&in.Quota); err != nil {
			return api.ApiKeyCreated{}, err
		}
		until, err := personalExpiry(in.Days)
		if err != nil {
			return api.ApiKeyCreated{}, err
		}
		id, key, me := wire.ReplicaID(), wire.NewSecret("yk-"), actor(ctx)
		auditOf(ctx).object, auditOf(ctx).detail = "api-key/"+id, "个人密钥，名称 "+in.Name
		err = s.db.Tx(ctx, func(tx pgx.Tx) error {
			var open bool
			if err := tx.QueryRow(ctx, `SELECT self_service FROM projects WHERE name=$1`, project).Scan(&open); err != nil {
				return err
			}
			if !open {
				return forbidden("项目 %s 没有打开密钥自助。请找项目管理员要一把密钥", project)
			}
			if err := roomForKey(ctx, tx, me, project); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO api_keys (id, name, hash, prefix, services, owner, person, expires_at, project, quota) VALUES ($1,$2,$3,$4,$5,$6,$6,$7,$8,$9)`,
				id, strings.TrimSpace(in.Name), wire.HashKey(key), key[:9], nonNil(in.Services), me, until, project, store.JSON(in.Quota))
			return err
		})
		if err != nil {
			return api.ApiKeyCreated{}, err
		}
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyCreated", "建了个人密钥 "+in.Name)
		s.wake()
		v, err := s.keyView(ctx, id)
		return api.ApiKeyCreated{Key: key, ApiKey: v}, err
	}()
	w.Header().Set("Cache-Control", "no-store")
	reply(w, r, http.StatusCreated, out, err)
}

// myKey 读出自己的一把密钥。别人的、应用密钥、已吊销的都说不存在。
func myKey(ctx context.Context, tx pgx.Tx, id string) (apiKey, error) {
	k, err := store.One[apiKey](ctx, tx, `SELECT * FROM api_keys WHERE id=$1 AND person=$2 AND NOT revoked FOR UPDATE`, id, actor(ctx))
	return k, orNotFound(err, "个人密钥", id)
}

// RenewMyApiKey 续期，密钥不变。过期了的也能续；项目关掉自助以后，已有的照样能续。
func (s *Server) RenewMyApiKey(w http.ResponseWriter, r *http.Request, id string) { //nolint:revive // 名字由规范生成
	out, err := func() (api.ApiKey, error) {
		var in api.ApiKeyRenew
		if err := readJSON(w, r, &in); err != nil {
			return api.ApiKey{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "api-key/" + id
		until, err := personalExpiry(in.Days)
		if err != nil {
			return api.ApiKey{}, err
		}
		var name string
		err = s.db.Tx(ctx, func(tx pgx.Tx) error {
			k, err := myKey(ctx, tx, id)
			if err != nil {
				return err
			}
			if name = k.Name; k.ExpiresAt.Before(time.Now()) {
				if err := roomForKey(ctx, tx, k.Person, k.Project); err != nil {
					return err
				}
			}
			_, err = tx.Exec(ctx, `UPDATE api_keys SET expires_at=$2, version=version+1 WHERE id=$1`, id, until)
			return err
		})
		if err != nil {
			return api.ApiKey{}, err
		}
		detail := name + " 续期到 " + until.Format(time.DateOnly)
		auditOf(ctx).detail = detail
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyRenewed", "个人密钥 "+detail)
		s.wake()
		return s.keyView(ctx, id)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// RevokeMyApiKey 吊销自己的一把密钥。
func (s *Server) RevokeMyApiKey(w http.ResponseWriter, r *http.Request, id string) { //nolint:revive // 名字由规范生成
	ctx := r.Context()
	auditOf(ctx).object = "api-key/" + id
	var name string
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		k, err := myKey(ctx, tx, id)
		if err != nil {
			return err
		}
		name = k.Name
		_, err = tx.Exec(ctx, `UPDATE api_keys SET revoked=true, version=version+1 WHERE id=$1`, id)
		return err
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyRevoked", "吊销了个人密钥 "+name)
		s.wake()
	}
	noContent(w, r, err)
}

// SetSelfService 打开或关掉一个项目的密钥自助。
func (s *Server) SetSelfService(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Project, error) {
		var in api.SelfService
		if err := readJSON(w, r, &in); err != nil {
			return api.Project{}, err
		}
		ctx := r.Context()
		detail := "关掉密钥自助"
		if in.Keys {
			detail = "打开密钥自助"
		}
		auditOf(ctx).object, auditOf(ctx).detail = "project/"+name, detail
		tag, err := s.db.Exec(ctx, `UPDATE projects SET self_service=$2, version=version+1, updated_at=now() WHERE name=$1`, name, in.Keys)
		if err != nil {
			return api.Project{}, err
		}
		if tag.RowsAffected() == 0 {
			return api.Project{}, notFound("项目", name)
		}
		s.emit(ctx, api.LevelInfo, "project/"+name, "ProjectUpdated", detail)
		return s.projectView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}
