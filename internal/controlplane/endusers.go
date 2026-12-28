// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// 最终用户的用量按天记，见设计 17“看得更细的用量”。

const (
	// endUserCap 是一把密钥一天最多记多少个不同的最终用户，多出来的合成一行。
	// 值是调用方自己填的，不设上限的话，每个请求换一个就能把数据库撑满。
	endUserCap  = 10_000
	endUserDays = 90
)

type endUserKey struct {
	day              time.Time
	id               string // 密钥
	user             string
	service, project string
}

func (k endUserKey) compare(o endUserKey) int {
	return cmp.Or(k.day.Compare(o.day), cmp.Compare(k.id, o.id), cmp.Compare(k.user, o.user), cmp.Compare(k.service, o.service), cmp.Compare(k.project, o.project))
}

// tally 是一组请求的次数和 token 数。
type tally struct{ requests, in, cached, out, reasoning, images, cost, errors, rejected int64 }

func (t *tally) add(r *pb.RequestRecord) {
	t.requests++
	t.in += r.InputTokens
	t.cached += r.CachedTokens
	t.out += r.OutputTokens
	t.reasoning += r.ReasoningTokens
	t.images += r.Images
	t.cost += r.Cost
	switch {
	case r.Rejected:
		t.rejected++
	case failed(r.Status):
		t.errors++
	}
}

func (t *tally) merge(o *tally) {
	t.requests += o.requests
	t.in += o.in
	t.cached += o.cached
	t.out += o.out
	t.reasoning += o.reasoning
	t.images += o.images
	t.cost += o.cost
	t.errors += o.errors
	t.rejected += o.rejected
}

// endUserBatch 是一批用量里要按最终用户记的部分。
type endUserBatch struct {
	sums  map[endUserKey]*tally
	order []endUserKey // 按出现的先后，名额不够时先到先得
}

func (b *endUserBatch) add(at time.Time, r *pb.RequestRecord) {
	if !r.ByEndUser {
		return
	}
	y, m, d := at.Date()
	k := endUserKey{time.Date(y, m, d, 0, 0, 0, 0, time.UTC), r.KeyId, r.EndUser, r.Service, r.Project}
	if b.sums == nil {
		b.sums = map[endUserKey]*tally{}
	}
	if b.sums[k] == nil {
		b.sums[k] = &tally{}
		b.order = append(b.order, k)
	}
	b.sums[k].add(r)
}

// save 写进数据库。名额用完以后，新出现的最终用户合成一行。
func (b *endUserBatch) save(ctx context.Context, tx pgx.Tx) error {
	type owner struct {
		day time.Time
		id  string
	}
	named := map[owner][]string{}
	for _, k := range b.order {
		o := owner{k.day, k.id}
		if k.user != "" && !slices.Contains(named[o], k.user) {
			named[o] = append(named[o], k.user)
		}
	}
	// 按固定的顺序锁，几个网关同时上报时不会互相等。
	for _, o := range slices.SortedFunc(maps.Keys(named), func(x, y owner) int { return cmp.Or(x.day.Compare(y.day), cmp.Compare(x.id, y.id)) }) {
		var n int
		if err := tx.QueryRow(ctx, `INSERT INTO end_user_counts AS t (day, key_id) VALUES ($1,$2) ON CONFLICT (day, key_id) DO UPDATE SET named=t.named RETURNING named`, o.day, o.id).Scan(&n); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT end_user FROM end_user_days WHERE day=$1 AND key_id=$2 AND end_user=ANY($3)`, o.day, o.id, named[o])
		if err != nil {
			return err
		}
		known, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		fresh := slices.DeleteFunc(named[o], func(u string) bool { return slices.Contains(known, u) })
		room := max(0, min(len(fresh), endUserCap-n))
		if room > 0 {
			if _, err := tx.Exec(ctx, `UPDATE end_user_counts SET named=named+$3 WHERE day=$1 AND key_id=$2`, o.day, o.id, room); err != nil {
				return err
			}
		}
		b.fold(o.day, o.id, fresh[room:])
	}
	q := &pgx.Batch{}
	for _, k := range slices.SortedFunc(maps.Keys(b.sums), endUserKey.compare) {
		t := b.sums[k]
		q.Queue(`INSERT INTO end_user_days AS t (day, key_id, end_user, service, project, requests, input_tokens, cached_tokens, output_tokens, reasoning_tokens, images, errors, cost, rejected) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (key_id, end_user, service, project, day) DO UPDATE SET requests=t.requests+excluded.requests, input_tokens=t.input_tokens+excluded.input_tokens, cached_tokens=t.cached_tokens+excluded.cached_tokens,
			output_tokens=t.output_tokens+excluded.output_tokens, reasoning_tokens=t.reasoning_tokens+excluded.reasoning_tokens, images=t.images+excluded.images, errors=t.errors+excluded.errors, cost=t.cost+excluded.cost, rejected=t.rejected+excluded.rejected`,
			k.day, k.id, k.user, k.service, k.project, t.requests, t.in, t.cached, t.out, t.reasoning, t.images, t.errors, t.cost, t.rejected)
	}
	return tx.SendBatch(ctx, q).Close()
}

// fold 把名额外的最终用户合成一行。
func (b *endUserBatch) fold(day time.Time, id string, users []string) {
	if len(users) == 0 {
		return
	}
	drop := map[string]bool{}
	for _, u := range users {
		drop[u] = true
	}
	for k, t := range b.sums {
		if !drop[k.user] || k.id != id || !k.day.Equal(day) {
			continue
		}
		delete(b.sums, k)
		k.user = wire.OtherEndUsers
		if b.sums[k] == nil { // 遍历时加进来的键不会再被 drop 命中
			b.sums[k] = &tally{}
		}
		b.sums[k].merge(t)
	}
}

var endUsersPB = map[api.EndUsers]pb.EndUsers{api.EndUsersPlain: pb.EndUsers_END_USERS_PLAIN, api.EndUsersHash: pb.EndUsers_END_USERS_HASH}

// endUserKey 是算最终用户的哈希用的密钥。
func (s *Server) endUserKey() []byte { return s.box.Derive("end-user") }
