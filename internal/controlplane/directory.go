// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
)

// 登录只管 24 小时，个人密钥要管几个月，所以要定时和 LDAP 核对：人走了、账号停了、换了用户组，密钥跟着变。
// 单点登录查不到对方的账号状态，只能靠“多久没登录”。见设计 17“人走了，个人密钥多久失效”。
const (
	directoryEvery = 12 * time.Hour // 说好一天内失效；一天核对两遍，中间失败一次也赶得上
	directoryRetry = time.Hour
	directoryLimit = 10 * time.Minute
	// 一次要停掉的人超过这么多、又超过一成时先不动，多半是查找条件改错了。
	directoryMany = 5
)

func (s *Server) directoryLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !s.globalSettings().Identity.Ldap.Enabled {
			continue
		}
		last, err := s.directoryState(ctx)
		if err != nil || !directoryDue(&last, time.Now()) {
			continue
		}
		if _, err := s.checkDirectory(ctx, nil); err != nil && ctx.Err() == nil {
			slog.Error("和 LDAP 核对账号失败", "err", err)
		}
	}
}

// directoryDue 判断该不该再核对一遍。上次没核对成的早点再试。
func directoryDue(last *api.DirectoryCheck, now time.Time) bool {
	wait := directoryEvery
	if last.Problem != "" {
		wait = directoryRetry
	}
	return last.CheckedAt == nil || now.Sub(*last.CheckedAt) >= wait
}

func (s *Server) directoryState(ctx context.Context) (out api.DirectoryCheck, err error) {
	err = s.db.QueryRow(ctx, `SELECT directory_check FROM cluster`).Scan(&out)
	out.Held = nonNil(out.Held)
	return out, err
}

// member 是要核对的一个人。projects 只有用户组带来的，manual 是管理员另外加的。
type member struct {
	user
	Manual []string `db:"manual"`
}

// placement 是核对出来的一个人应有的样子。lost 不为空表示他不能再用了。
type placement struct {
	name, lost string
	role       api.Role
	projects   []string
	stops      string // 改了以后他有密钥会停，写明为什么；空表示不会
}

// checkDirectory 和 LDAP 核对一遍全部 LDAP 账号。confirmed 是管理员确认过可以停掉的人。
// 连不上、查到一半出错时什么都不改，原因记在结果里。
func (s *Server) checkDirectory(ctx context.Context, confirmed []string) (api.DirectoryCheck, error) {
	s.directoryMu.Lock()
	defer s.directoryMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, directoryLimit)
	defer cancel()
	set := s.globalSettings().Identity
	if !set.Ldap.Enabled {
		return api.DirectoryCheck{}, invalid("没有启用 LDAP，不用核对")
	}
	last, err := s.directoryState(ctx)
	if err != nil {
		return last, err
	}
	out := api.DirectoryCheck{CheckedAt: timePtr(time.Now()), Held: []api.DirectoryChange{}}
	us, err := store.Many[member](ctx, s.db, `SELECT u.*, (SELECT coalesce(array_agg(project ORDER BY project), '{}') FROM project_members m WHERE m.user_name=u.name AND m.source='directory') AS projects,
		(SELECT coalesce(array_agg(project), '{}') FROM project_members m WHERE m.user_name=u.name AND m.source='manual') AS manual FROM users u WHERE u.source='ldap' AND NOT u.disabled ORDER BY u.name`)
	if err != nil {
		return last, err
	}
	changes, err := s.compareDirectory(ctx, &set, us)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return last, err
		}
		slog.Warn("和 LDAP 核对账号失败，保持原样", "url", set.Ldap.Url, "err", err)
		out.Problem, out.Held = err.Error(), last.Held
		if last.Problem == "" { // 一直连不上时只记第一次
			s.emit(ctx, api.LevelWarn, "directory", "DirectoryCheckFailed", "和 LDAP 核对账号失败，个人密钥都保持原样，一小时后再试。"+out.Problem)
		}
		return out, s.saveDirectory(ctx, out)
	}
	out.Checked = len(us)
	active, fresh := 0, 0
	for i := range us {
		if us[i].Lost == "" {
			active++
		}
	}
	for _, c := range changes {
		if c.stops == "" {
			continue
		}
		out.Held = append(out.Held, api.DirectoryChange{User: c.name, Reason: c.stops})
		if !slices.Contains(confirmed, c.name) {
			fresh++
		}
	}
	if fresh > directoryMany && fresh*10 > active {
		s.emit(ctx, api.LevelSerious, "directory", "DirectoryCheckHeld", fmt.Sprintf("和 LDAP 核对后，有 %d 个人的密钥要停掉（共 %d 人），太多了，先不动。请到“用户与角色 → 企业账号登录”里确认：查找条件有没有改错", len(out.Held), active))
		return out, s.saveDirectory(ctx, out)
	}
	out.Changed, out.Held = len(changes), []api.DirectoryChange{}
	if len(changes) > 0 {
		if err := s.locked(ctx, func(tx pgx.Tx) error { return applyDirectory(ctx, tx, changes) }); err != nil {
			return last, err
		}
		for _, c := range changes {
			if c.stops != "" {
				s.emit(ctx, api.LevelInfo, "user/"+c.name, "DirectoryUserChanged", "和 LDAP 核对："+c.stops)
			}
		}
		s.wake()
	}
	return out, s.saveDirectory(ctx, out)
}

func applyDirectory(ctx context.Context, tx pgx.Tx, changes []placement) error {
	for _, c := range changes {
		if c.lost == "" {
			if err := placePerson(ctx, tx, c.name, c.role, c.projects); err != nil {
				return err
			}
			continue
		}
		// 角色和项目留着：账号恢复后，下次核对或登录会重新算。
		if _, err := tx.Exec(ctx, `UPDATE users SET lost_reason=$2 WHERE name=$1`, c.name, c.lost); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_name=$1`, c.name); err != nil {
			return err
		}
	}
	return forgetMarks(ctx, tx)
}

func (s *Server) saveDirectory(ctx context.Context, v api.DirectoryCheck) error {
	_, err := s.db.Exec(ctx, `UPDATE cluster SET directory_check=$1`, store.JSON(v))
	return err
}

// compareDirectory 逐个查 LDAP，返回和现在不一样的人。任何一个查不成都算失败：分不清是人没了还是服务器有问题。
func (s *Server) compareDirectory(ctx context.Context, set *api.Identity, us []member) ([]placement, error) {
	if len(us) == 0 {
		return nil, nil
	}
	c, err := s.ldapDial(ctx, set.Ldap)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	if err := s.ldapBind(ctx, c, set.Ldap); err != nil {
		return nil, err
	}
	known := map[string]bool{}
	names, err := s.projectNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		known[n] = true
	}
	var out []placement
	for i := range us {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		u := &us[i]
		who, found, err := ldapAgain(c, set.Ldap, &u.user)
		if err != nil {
			return nil, err
		}
		p := placement{name: u.Name}
		switch {
		case !found:
			p.lost = "在 LDAP 里查不到这个人"
		case who.locked:
			p.lost = "账号在 LDAP 里已停用"
		default:
			if p.role, p.projects = mapGroups(set, api.UserLdap, who.groups); p.role == "" {
				p.lost = "所在的用户组都没有对应的角色"
			}
		}
		if p.lost != "" {
			if p.lost != u.Lost {
				if u.Lost == "" {
					p.stops = p.lost
				}
				out = append(out, p)
			}
			continue
		}
		p.projects = slices.DeleteFunc(slices.Sorted(slices.Values(p.projects)), func(n string) bool { return !known[n] })
		if left := slices.DeleteFunc(slices.Clone(u.Projects), func(n string) bool { return slices.Contains(p.projects, n) || slices.Contains(u.Manual, n) }); len(left) > 0 && u.Lost == "" && p.role != api.RoleAdmin {
			p.stops = "换了用户组，不再属于项目 " + strings.Join(left, "、")
		}
		if u.Lost != "" || p.role != u.Role || !slices.Equal(p.projects, u.Projects) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *Server) projectNames(ctx context.Context) (names []string, err error) {
	err = s.db.QueryRow(ctx, `SELECT coalesce(array_agg(name), '{}') FROM projects`).Scan(&names)
	return names, err
}

// ldapAgain 找回以前登录过的一个人。先按用户名找；改过名的，再按不变的标识找。
func ldapAgain(c *ldap.Conn, set api.LdapSettings, u *user) (person, bool, error) {
	who, _, err := ldapEntry(c, set, set.BaseDn, ldap.ScopeWholeSubtree, userFilter(set, ldap.EscapeFilter(u.Name)), u.Name)
	if err == nil && who.subject == u.Subject {
		return who, true, nil
	}
	if err != nil && !errors.Is(err, errBadPassword) {
		return who, false, err
	}
	base, scope, id := set.BaseDn, ldap.ScopeWholeSubtree, "(entryUUID="+ldap.EscapeFilter(u.Subject)+")"
	if b, err := hex.DecodeString(u.Subject); err == nil && len(b) == 16 { // AD 的 objectGUID 是二进制
		id = "(objectGUID=" + ldap.EscapeFilter(string(b)) + ")"
	} else if strings.Contains(u.Subject, "=") {
		base, scope, id = u.Subject, ldap.ScopeBaseObject, ""
	}
	who, _, err = ldapEntry(c, set, base, scope, "(&"+id+userFilter(set, "*")+")", u.Name)
	if errors.Is(err, errBadPassword) {
		return who, false, nil
	}
	return who, err == nil, err
}

// GetDirectoryCheck 返回最近一次核对的结果。
func (s *Server) GetDirectoryCheck(w http.ResponseWriter, r *http.Request) {
	out, err := s.directoryState(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

// RunDirectoryCheck 马上核对一遍。
func (s *Server) RunDirectoryCheck(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.DirectoryCheck, error) {
		var in api.DirectoryCheckRun
		if err := readJSON(w, r, &in); err != nil {
			return api.DirectoryCheck{}, err
		}
		a := auditOf(r.Context())
		if a.object = "directory"; len(in.Confirm) > 0 {
			a.detail = "确认停掉 " + strings.Join(in.Confirm, "、")
		}
		return s.checkDirectory(r.Context(), in.Confirm)
	}()
	reply(w, r, http.StatusOK, out, err)
}
