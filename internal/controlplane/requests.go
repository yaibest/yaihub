// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
)

// requestDays 是请求记录保留的天数。
const requestDays = 7

// requestRow 是请求记录的一行。密钥的名字和项目查询时才补上，改名后看到的是新的。
type requestRow struct {
	Seq        int64           `db:"seq"`
	Time       time.Time       `db:"time"`
	ID         string          `db:"id"`
	Key        string          `db:"key_id"`
	Service    string          `db:"service"`
	Model      string          `db:"model"`
	Endpoint   string          `db:"endpoint"`
	Gateway    string          `db:"gateway"`
	Deployment string          `db:"deployment"`
	ReplicaID  string          `db:"replica_id"`
	Replica    int             `db:"replica_index"`
	Attempts   int             `db:"attempts"`
	Status     int             `db:"status"`
	Code       string          `db:"code"`
	Stage      string          `db:"stage"`
	Stages     json.RawMessage `db:"stages"`
	Ttft       float64         `db:"ttft_ms"`
	Latency    float64         `db:"latency_ms"`
	In         int64           `db:"input_tokens"`
	Out        int64           `db:"output_tokens"`
	Stream     bool            `db:"stream"`
	KeyName    string          `db:"key_name"`
	Person     string          `db:"person"`
	Project    string          `db:"project"`
}

const (
	requestColumns = `SELECT l.*, coalesce(k.name,'') AS key_name, coalesce(k.person,'') AS person, coalesce(k.project, v.project, '') AS project`
	requestTables  = ` FROM request_logs l LEFT JOIN api_keys k ON k.id=l.key_id LEFT JOIN services v ON v.name=l.service`
)

func (x *requestRow) view() api.RequestLog {
	out := api.RequestLog{Time: x.Time, Id: x.ID, Project: x.Project, Key: x.Key, KeyName: x.KeyName, Service: x.Service, Model: x.Model, Endpoint: x.Endpoint, Gateway: x.Gateway,
		Deployment: x.Deployment, Replica: x.Replica, ReplicaId: x.ReplicaID, Attempts: x.Attempts, Status: x.Status, Code: x.Code, Stage: api.RequestStage(x.Stage), Stages: map[string]float64{},
		TtftMs: x.Ttft, LatencyMs: x.Latency, InputTokens: x.In, OutputTokens: x.Out, Stream: x.Stream}
	_ = json.Unmarshal(x.Stages, &out.Stages)
	out.KeyName, out.User = keyTitle(x.Key, x.KeyName, x.Person)
	return out
}

func (x *requestRow) shipped() shipped {
	level, severity := api.LevelInfo, 6
	if x.Code != "" {
		level, severity = api.LevelWarn, 4
	}
	return shipped{id: x.Seq, at: x.Time, kind: "request", level: level, severity: severity, body: store.JSON(x.view())}
}

// requestRows 把网关报来的记录变成要写入的行，按列名的顺序。太旧的不要：那一天的分区已经或马上要删掉。
func requestRows(gateway string, in []*pb.RequestLog, now time.Time) (rows [][]any, days []time.Time) {
	for _, r := range in {
		at := time.UnixMilli(r.UnixMs)
		if at.After(now.Add(5 * time.Minute)) {
			at = now
		}
		if at.Before(now.AddDate(0, 0, -requestDays)) {
			continue
		}
		if d := at.UTC().Truncate(24 * time.Hour); !slices.Contains(days, d) {
			days = append(days, d)
		}
		stages := r.Stages
		if stages == nil {
			stages = map[string]float64{}
		}
		rows = append(rows, []any{at, r.Id, r.KeyId, r.Service, r.Model, r.Endpoint, gateway, r.Deployment, r.ReplicaId, r.ReplicaIndex, r.Attempts, r.Status, r.Code, r.Stage, store.JSON(stages),
			r.TtftMs, r.LatencyMs, r.InputTokens, r.OutputTokens, r.Stream})
	}
	return rows, days
}

// saveRequests 保存请求记录，和同一批用量在一个事务里，所以也不会重复。
func saveRequests(ctx context.Context, tx pgx.Tx, rows [][]any, omitted []*pb.OmittedRequests) error {
	if len(rows) > 0 {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"request_logs"}, []string{"time", "id", "key_id", "service", "model", "endpoint", "gateway", "deployment", "replica_id", "replica_index", "attempts", "status", "code", "stage", "stages",
			"ttft_ms", "latency_ms", "input_tokens", "output_tokens", "stream"}, pgx.CopyFromRows(rows)); err != nil {
			return err
		}
	}
	// 顺序固定，原因同 saveUsage。
	slices.SortFunc(omitted, func(a, b *pb.OmittedRequests) int {
		return cmp.Or(cmp.Compare(a.Minute, b.Minute), cmp.Compare(a.KeyId, b.KeyId))
	})
	b := &pgx.Batch{}
	for _, o := range omitted {
		b.Queue(`INSERT INTO request_omitted AS t (minute, key_id, failed, slow) VALUES ($1,$2,$3,$4) ON CONFLICT (minute, key_id) DO UPDATE SET failed=t.failed+excluded.failed, slow=t.slow+excluded.slow`,
			time.Unix(o.Minute*60, 0), o.KeyId, o.Failed, o.Slow)
	}
	return tx.SendBatch(ctx, b).Close()
}

// ListRequests 查失败的和慢的请求。看得到密钥或服务之一就看得到，自己的总看得到，和用量一样；密钥不对的请求不属于任何项目，只有管理员看得到。
func (s *Server) ListRequests(w http.ResponseWriter, r *http.Request, p api.ListRequestsParams) {
	out, err := func() (out api.RequestList, err error) {
		if p.Kind != "" && !p.Kind.Valid() {
			return out, invalid("kind 应为 failed 或 slow")
		}
		if p.Id = strings.TrimSpace(p.Id); p.Id == "" {
			if p.Until.IsZero() {
				p.Until = time.Now().Add(time.Minute)
			}
			if p.Since.IsZero() {
				p.Since = p.Until.Add(-24 * time.Hour)
			}
		} else {
			p.Since, p.Until = time.Time{}, time.Time{}
		}
		ctx, scope := r.Context(), managedScope(r.Context())
		plain := plainUser(ctx) != nil
		if plain && p.Deployment != "" {
			return out, forbidden("使用者看不到部署，不能按部署筛选")
		}
		own, err := s.keysOf(ctx, actor(ctx))
		if err != nil {
			return out, err
		}
		of, err := s.keysOf(ctx, p.User)
		if err != nil {
			return out, err
		}
		where := ` WHERE ($1='' OR l.id=$1) AND ($2='' OR (l.code<>'')=($2='failed')) AND ($3='' OR l.key_id=$3) AND ($4='' OR l.service=$4) AND ($5='' OR l.deployment=$5)
			AND ($6::text[] IS NULL OR k.project=ANY($6) OR v.project=ANY($6) OR l.key_id=ANY($10)) AND ($11::text[] IS NULL OR l.key_id=ANY($11)) AND ($7='' OR coalesce(k.project, v.project, '')=$7)
			AND ($8::timestamptz IS NULL OR l.time>=$8) AND ($9::timestamptz IS NULL OR l.time<$9)`
		args := []any{p.Id, string(p.Kind), p.Key, p.Service, p.Deployment, scope, p.Project, timePtr(p.Since), timePtr(p.Until), own, of}
		if err := s.db.QueryRow(ctx, `SELECT count(*)`+requestTables+where, args...).Scan(&out.Total); err != nil {
			return out, err
		}
		rows, err := store.Many[requestRow](ctx, s.db, requestColumns+requestTables+where+` ORDER BY l.time DESC, l.seq DESC LIMIT $12 OFFSET $13`, append(args, limitOf(p.Limit, 100, 1000), max(p.Offset, 0))...)
		if err != nil {
			return out, err
		}
		out.Items = make([]api.RequestLog, len(rows))
		for i := range rows {
			out.Items[i] = rows[i].view()
			if x := &out.Items[i]; plain {
				x.Gateway, x.Deployment, x.Replica, x.ReplicaId, x.Attempts = "", "", 0, "", 0
			}
		}
		if p.Id != "" {
			return out, nil
		}
		err = s.db.QueryRow(ctx, `SELECT coalesce(sum(failed),0)::bigint, coalesce(sum(slow),0)::bigint FROM request_omitted o LEFT JOIN api_keys k ON k.id=o.key_id
			WHERE minute>=date_trunc('minute', $1::timestamptz) AND minute<$2 AND ($3='' OR o.key_id=$3) AND ($4::text[] IS NULL OR k.project=ANY($4) OR o.key_id=ANY($6)) AND ($5='' OR k.project=$5) AND ($7::text[] IS NULL OR o.key_id=ANY($7))`,
			p.Since, p.Until, p.Key, scope, p.Project, own, of).Scan(&out.OmittedFailed, &out.OmittedSlow)
		return out, err
	}()
	reply(w, r, http.StatusOK, out, err)
}
