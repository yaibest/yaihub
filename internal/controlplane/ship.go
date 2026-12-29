// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/version"
)

const (
	shipEvery = 3 * time.Second
	shipBatch = 500
)

// shipped 是一条要外送的记录。
type shipped struct {
	id       int64
	at       time.Time
	kind     string // event、audit、request
	level    api.Level
	severity int // syslog 的严重程度
	body     json.RawMessage
}

func (e event) shipped() shipped {
	sev := map[api.Level]int{api.LevelInfo: 6, api.LevelGood: 5, api.LevelWarn: 4, api.LevelSerious: 3, api.LevelCritical: 2}[e.Level]
	return shipped{id: e.ID, at: e.Time, kind: "event", level: e.Level, severity: sev, body: store.JSON(e.view())}
}

func checkSinks(ctx context.Context, q store.Querier, xs []api.LogSink) error {
	seen := map[string]bool{}
	for _, x := range xs {
		if err := checkNamed("日志外送目标", x.Name, seen); err != nil {
			return err
		}
		if !x.Type.Valid() {
			return invalid("日志外送目标 %s 的类型应为 loki、otlp 或 syslog", x.Name)
		}
		if x.Type == api.SinkSyslog {
			u, err := url.Parse(x.Address)
			if err != nil || u.Port() == "" || !slices.Contains([]string{"tls", "tcp", "udp"}, u.Scheme) {
				return invalid("syslog 地址应为 tls://主机:6514 这样的形式，也可以用 tcp:// 或 udp://")
			}
		} else if !httpURL(x.Address) {
			return invalid("日志外送目标 %s 的地址应为 http:// 或 https:// 开头的地址", x.Name)
		}
		if !x.Events && !x.Audit && !x.Requests {
			return invalid("日志外送目标 %s 至少要选事件、审计日志、请求记录之一", x.Name)
		}
		if err := checkSecret(ctx, q, x.HeaderSecret, ""); err != nil {
			return err
		}
	}
	return nil
}

// shipLoop 把事件、审计日志、请求记录送到外部日志系统。每个目标记住送到了第几条，送成功才前移，断了多久都能接着送。
func (s *Server) shipLoop(ctx context.Context) {
	t := time.NewTicker(shipEvery)
	defer t.Stop()
	states := map[string]*shipState{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.shipAll(ctx, states)
	}
}

// shipState 是一个目标的一路日志在内存里的状态，重启后重新开始也没关系。
type shipState struct {
	ready int64 // 上一轮看到的最大编号
	size  int
	fails int
	next  time.Time
}

func (s *Server) shipAll(ctx context.Context, states map[string]*shipState) {
	sinks := s.globalSettings().LogSinks
	var maxID [3]int64
	if err := s.db.QueryRow(ctx, `SELECT `+streamEnd("events")+`, `+streamEnd("audit")+`, `+streamEnd("requests")).Scan(&maxID[0], &maxID[1], &maxID[2]); err != nil {
		return
	}
	var keep []string
	var wg sync.WaitGroup
	for i := range sinks {
		x := &sinks[i]
		for j, stream := range []string{"events", "audit", "requests"} {
			if on := []bool{x.Events, x.Audit, x.Requests}[j]; !on {
				continue
			}
			key := x.Name + "/" + stream
			keep = append(keep, key)
			// 新加的目标从现在开始送，不补历史。
			if _, err := s.db.Exec(ctx, `INSERT INTO ship_cursors (sink, stream, last_id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, x.Name, stream, maxID[j]); err != nil {
				return
			}
			st := states[key]
			if st == nil {
				st = &shipState{size: shipBatch}
				states[key] = st
			}
			// 编号先分配、后提交，刚写入的编号可能有空缺；只送上一轮就已经看到的编号。
			ready := st.ready
			st.ready = maxID[j]
			if ready == 0 || time.Now().Before(st.next) {
				continue
			}
			wg.Go(func() { s.shipStream(ctx, x, stream, ready, st) })
		}
	}
	wg.Wait()
	_, _ = s.db.Exec(ctx, `DELETE FROM ship_cursors WHERE NOT (sink||'/'||stream = ANY($1))`, nonNil(keep))
}

// streamEnd 是查一路日志最大编号的语句。
func streamEnd(stream string) string {
	from := map[string]string{"events": `max(id) FROM events`, "audit": `max(id) FROM audit_logs`, "requests": `max(seq) FROM request_logs`}[stream]
	return `coalesce((SELECT ` + from + `),0)`
}

func (s *Server) readStream(ctx context.Context, stream string, after, upto int64, limit int) ([]shipped, error) {
	if stream == "events" {
		es, err := store.Many[event](ctx, s.db, `SELECT * FROM events WHERE id>$1 AND id<=$2 ORDER BY id LIMIT $3`, after, upto, limit)
		out := make([]shipped, len(es))
		for i := range es {
			out[i] = es[i].shipped()
		}
		return out, err
	}
	if stream == "requests" {
		rs, err := store.Many[requestRow](ctx, s.db, requestColumns+requestTables+` WHERE l.seq>$1 AND l.seq<=$2 ORDER BY l.seq LIMIT $3`, after, upto, limit)
		out := make([]shipped, len(rs))
		for i := range rs {
			out[i] = rs[i].shipped()
		}
		return out, err
	}
	as, err := store.Many[auditRow](ctx, s.db, `SELECT * FROM audit_logs WHERE id>$1 AND id<=$2 ORDER BY id LIMIT $3`, after, upto, limit)
	out := make([]shipped, len(as))
	for i, a := range as {
		sev, lv := 6, api.LevelInfo
		if a.Status >= 400 {
			sev, lv = 4, api.LevelWarn
		}
		out[i] = shipped{id: a.ID, at: a.Time, kind: "audit", level: lv, severity: sev, body: store.JSON(a.view())}
	}
	return out, err
}

func (s *Server) shipStream(ctx context.Context, x *api.LogSink, stream string, upto int64, st *shipState) {
	for range 20 { // 积压多时一轮多送几批，但不无限占着
		var after int64
		if err := s.db.QueryRow(ctx, `SELECT last_id FROM ship_cursors WHERE sink=$1 AND stream=$2`, x.Name, stream).Scan(&after); err != nil {
			return
		}
		rows, err := s.readStream(ctx, stream, after, upto, st.size)
		if err != nil || len(rows) == 0 {
			return
		}
		last := rows[len(rows)-1].id
		err = s.ship(ctx, x, rows)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			st.fails, st.size = 0, min(st.size*2, shipBatch)
			if _, err := s.db.Exec(ctx, `UPDATE ship_cursors SET last_id=$3, last_error='', updated_at=now() WHERE sink=$1 AND stream=$2`, x.Name, stream, last); err != nil {
				return
			}
			continue
		}
		var se *statusError
		if errors.As(err, &se) && (se.status == http.StatusBadRequest || se.status == http.StatusRequestEntityTooLarge || se.status == http.StatusUnprocessableEntity) {
			// 对方不接受内容。逐步减小批次找出是哪一条，只跳过那一条，别的照送。
			if len(rows) > 1 {
				st.size = max(len(rows)/2, 1)
				continue
			}
			slog.Error("日志外送跳过一条对方拒绝的记录", "sink", x.Name, "stream", stream, "id", last, "err", err)
			_, _ = s.db.Exec(ctx, `UPDATE ship_cursors SET last_id=$3, skipped=skipped+1, last_error=$4, updated_at=now() WHERE sink=$1 AND stream=$2`, x.Name, stream, last, fmt.Sprintf("跳过了编号 %d：%v", last, err))
			continue
		}
		st.fails++
		st.next = time.Now().Add(min(shipEvery<<min(st.fails, 8), 5*time.Minute))
		slog.Warn("日志外送失败，稍后重试", "sink", x.Name, "stream", stream, "err", err)
		_, _ = s.db.Exec(ctx, `UPDATE ship_cursors SET last_error=$3, updated_at=now() WHERE sink=$1 AND stream=$2`, x.Name, stream, err.Error())
		return
	}
}

// ship 把一批记录送到一个目标。
func (s *Server) ship(ctx context.Context, x *api.LogSink, rows []shipped) error {
	if x.Type == api.SinkSyslog {
		pool, err := s.trustPool(ctx)
		if err != nil {
			return err
		}
		return shipSyslog(ctx, x.Address, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, rows)
	}
	client, err := s.outbound(ctx)
	if err != nil {
		return err
	}
	head := map[string]string{}
	if x.HeaderSecret != "" {
		_, v, err := s.openSecret(ctx, s.db, x.HeaderSecret)
		if err != nil {
			return err
		}
		head["Authorization"] = strings.TrimSpace(v)
	}
	base := strings.TrimRight(x.Address, "/")
	if x.Type == api.SinkLoki {
		head["X-Scope-OrgID"] = x.Tenant
		_, err = post(ctx, client, base+"/loki/api/v1/push", head, lokiBody(rows))
		return err
	}
	b, err := post(ctx, client, base+"/v1/logs", head, otlpBody(rows))
	if err != nil {
		return err
	}
	var r struct {
		Partial struct {
			Rejected json.Number `json:"rejectedLogRecords"`
			Message  string      `json:"errorMessage"`
		} `json:"partialSuccess"`
	}
	if json.Unmarshal(b, &r) == nil {
		if n, _ := r.Partial.Rejected.Int64(); n > 0 { // 规范要求这种情况不重发
			slog.Warn("日志系统拒收了一部分记录", "sink", x.Name, "rejected", n, "reason", cut(r.Partial.Message, 200))
		}
	}
	return nil
}

// lokiBody 按类型和级别分流。对象名等取值很多的放在内容里，不做标签。
func lokiBody(rows []shipped) any {
	type stream struct {
		Stream map[string]string `json:"stream"`
		Values [][2]string       `json:"values"`
	}
	var out []*stream
	by := map[string]*stream{}
	for _, r := range rows {
		k := r.kind + "/" + string(r.level)
		if by[k] == nil {
			by[k] = &stream{Stream: map[string]string{"job": "yaihub", "kind": r.kind, "level": string(r.level)}}
			out = append(out, by[k])
		}
		by[k].Values = append(by[k].Values, [2]string{strconv.FormatInt(r.at.UnixNano(), 10), string(r.body)})
	}
	return map[string]any{"streams": out}
}

func otlpBody(rows []shipped) any {
	attr := func(k, v string) any { return map[string]any{"key": k, "value": map[string]string{"stringValue": v}} }
	number := map[api.Level]int{api.LevelInfo: 9, api.LevelGood: 10, api.LevelWarn: 13, api.LevelSerious: 17, api.LevelCritical: 21}
	recs := make([]any, len(rows))
	for i, r := range rows {
		recs[i] = map[string]any{"timeUnixNano": strconv.FormatInt(r.at.UnixNano(), 10), "observedTimeUnixNano": strconv.FormatInt(time.Now().UnixNano(), 10),
			"severityNumber": number[r.level], "severityText": string(r.level), "body": map[string]string{"stringValue": string(r.body)}, "attributes": []any{attr("yaihub.kind", r.kind)}}
	}
	return map[string]any{"resourceLogs": []any{map[string]any{
		"resource":  map[string]any{"attributes": []any{attr("service.name", "yaihub"), attr("service.version", version.Version)}},
		"scopeLogs": []any{map[string]any{"scope": map[string]string{"name": "yaihub"}, "logRecords": recs}}}}}
}

// syslogLine 是一条 RFC 5424 消息。事件用 local0，审计用 log audit。
func syslogLine(r shipped, host string) string {
	facility := 16
	if r.kind == "audit" {
		facility = 13
	}
	return fmt.Sprintf("<%d>1 %s %s yaihub - %s - %s", facility*8+r.severity, r.at.UTC().Format("2006-01-02T15:04:05.000000Z"), host, r.kind, r.body)
}

// shipSyslog 每批开一个连接。TCP 和 TLS 用长度前缀分帧；syslog 没有应答，只能等对方正常关闭连接来确认没有中途断开。
func shipSyslog(ctx context.Context, address string, tc *tls.Config, rows []shipped) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	network := "tcp"
	if u.Scheme == "udp" {
		network = "udp"
	}
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, u.Host)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(outboundLimit))
	if u.Scheme == "tls" {
		tc.ServerName = u.Hostname()
		t := tls.Client(conn, tc)
		if err := t.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = t
	}
	host, _ := os.Hostname()
	host = orElse(strings.ReplaceAll(host, " ", "-"), "-")
	var b strings.Builder
	for _, r := range rows {
		l := syslogLine(r, host)
		if network == "udp" {
			if _, err := conn.Write([]byte(cut(l, 60000))); err != nil {
				return err
			}
			time.Sleep(2 * time.Millisecond) // UDP 没有应答，一口气发完会撑满对方的缓冲区，丢了也不知道
			continue
		}
		b.WriteString(strconv.Itoa(len(l)) + " " + l)
	}
	if network == "udp" {
		return nil
	}
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return err
	}
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		if err := c.CloseWrite(); err != nil {
			return err
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = io.Copy(io.Discard, conn)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return nil // 有的服务器不主动关闭
	}
	return err
}
