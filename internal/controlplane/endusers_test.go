// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// usage 查用量，返回这一页和总行数。
func (x *client) usage(query string) (rows []api.UsageRow, total int) {
	x.t.Helper()
	req, _ := http.NewRequest("GET", x.base+"/usage?"+query, nil)
	req.Header.Set("Authorization", "Bearer "+x.token)
	res, err := x.http.Do(req)
	if err != nil {
		x.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || json.Unmarshal(b, &rows) != nil {
		x.t.Fatalf("%s：%d %s", query, res.StatusCode, b)
	}
	total, _ = strconv.Atoi(res.Header.Get("X-Total-Count"))
	return rows, total
}

// 每把密钥每天最多记 1 万个不同的最终用户，多出来的合成一行，一个请求都不少。
func TestEndUserCap(t *testing.T) { // 2-L4
	t.Parallel()
	c := newCluster(t, nil)
	const gateways, each, batch = 4, 3000, 500
	now := time.Now()
	record := func(key, user string, at time.Time) *pb.RequestRecord {
		return &pb.RequestRecord{UnixMs: at.UnixMilli(), KeyId: key, Service: "svc", Project: "default", InputTokens: 10, CachedTokens: 4, OutputTokens: 5, ReasoningTokens: 2, Status: 200, LatencyMs: 1, EndUser: user, ByEndUser: true}
	}
	save := func(id string, rs ...*pb.RequestRecord) {
		if _, err := c.s.saveUsage(t.Context(), "gw", &pb.UsageBatch{BatchId: id, Records: rs}); err != nil {
			t.Error(err)
		}
	}
	var wg sync.WaitGroup
	for g := range gateways { // 几个网关同时上报，各有一半的人是一样的
		wg.Go(func() {
			for from := 0; from < each; from += batch {
				var rs []*pb.RequestRecord
				for i := from; i < from+batch; i++ {
					rs = append(rs, record("big", fmt.Sprintf("only-%d-%d", g, i), now), record("big", fmt.Sprintf("both-%d", i), now), record("small", "one", now))
				}
				save(fmt.Sprintf("g%d-%d", g, from), rs...)
			}
		})
	}
	wg.Wait()
	const people = gateways*each + each // 1.5 万个不同的人
	count := func(sql string, args ...any) (n int64) {
		t.Helper()
		if err := c.s.db.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(DISTINCT end_user) FROM end_user_days WHERE key_id='big' AND end_user<>$1`, wire.OtherEndUsers); n != endUserCap || people <= endUserCap {
		t.Errorf("记下 %d 个最终用户，应为 %d", n, endUserCap)
	}
	if n := count(`SELECT sum(requests)::bigint FROM end_user_days WHERE key_id='big'`); n != 2*gateways*each {
		t.Errorf("一共 %d 个请求，应为 %d", n, 2*gateways*each)
	}
	if n := count(`SELECT requests FROM end_user_days WHERE key_id='small' AND end_user='one'`); n != gateways*each {
		t.Errorf("别的密钥不受影响：%d", n)
	}

	// 满了以后：记过的接着记，新来的进“其他”；没有写的单独一行；换一天重新数。
	var known string
	if err := c.s.db.QueryRow(t.Context(), `SELECT min(end_user) FROM end_user_days WHERE key_id='big' AND end_user LIKE 'only-%'`).Scan(&known); err != nil {
		t.Fatal(err)
	}
	was, others := count(`SELECT requests FROM end_user_days WHERE key_id='big' AND end_user=$1`, known), count(`SELECT requests FROM end_user_days WHERE key_id='big' AND end_user=$1`, wire.OtherEndUsers)
	yesterday := now.Add(-24 * time.Hour)
	save("full", record("big", known, now), record("big", "late-1", now), record("big", "late-2", now), record("big", "", now), record("big", "late-1", yesterday))
	save("full", record("big", known, now)) // 重复上报只算一次
	if n := count(`SELECT requests FROM end_user_days WHERE key_id='big' AND end_user=$1`, known); n != was+1 {
		t.Errorf("记过的 %d → %d", was, n)
	}
	if n := count(`SELECT requests FROM end_user_days WHERE key_id='big' AND end_user=$1`, wire.OtherEndUsers); n != others+2 {
		t.Errorf("其他 %d → %d", others, n)
	}
	if n := count(`SELECT count(*) FROM end_user_days WHERE key_id='big' AND end_user='late-1'`); n != 1 {
		t.Errorf("昨天的名额是另外算的：%d", n)
	}

	since := "&since=" + url.QueryEscape(now.Add(-time.Minute).Format(time.RFC3339))
	rows, total := c.admin.usage("groupBy=endUser&step=total&key=big&limit=3" + since)
	if len(rows) != 3 || total != endUserCap+2 || !rows[0].Others || rows[0].EndUser != "" || rows[0].Requests != others+2 || rows[1].Requests < rows[2].Requests {
		t.Errorf("共 %d 行：%+v", total, rows)
	}
	if rows, _ := c.admin.usage("groupBy=endUser&step=total&key=big&endUser=" + known + since); len(rows) != 1 || rows[0].EndUser != known || rows[0].InputTokens != 10*(was+1) || rows[0].CachedTokens != 4*(was+1) || rows[0].OutputTokens != 5*(was+1) || rows[0].ReasoningTokens != 2*(was+1) {
		t.Errorf("%+v", rows)
	}
	if _, b := c.admin.do("GET", "/usage?format=csv&groupBy=endUser&step=total&key=big"+since, nil); strings.Count(string(b), "\n") != endUserCap+3 || !strings.Contains(string(b), "其他（一天里超过 10000 个以后的）") {
		t.Errorf("CSV 应当全都有：%d 行", strings.Count(string(b), "\n"))
	}
}

// 密钥可以原样记、只记哈希，默认不记；各种汇总方式；谁看得到。
func TestEndUserUsage(t *testing.T) { // 2-L4
	t.Parallel()
	c, uma, pam, keys := team(t)
	a := c.admin
	made := func(name string, mode api.EndUsers) api.ApiKeyCreated {
		var k api.ApiKeyCreated
		pam.ok("POST", "/api-keys", api.ApiKeyInput{Name: name, Project: "red", EndUsers: mode}, &k)
		if want := cmp.Or(mode, api.EndUsersOff); k.ApiKey.EndUsers != want {
			t.Errorf("%s：%s", name, k.ApiKey.EndUsers)
		}
		return k
	}
	a.fails(http.StatusBadRequest, "POST", "/api-keys", api.ApiKeyInput{Name: "x", EndUsers: "all"})
	off, plain, hash := made("off", ""), made("plain", api.EndUsersPlain), made("hash", api.EndUsersHash)
	send := func(key, user string) int {
		req, _ := http.NewRequest("POST", c.gw+"/v1/chat/completions", strings.NewReader(`{"model":"red-svc","messages":[{"role":"user","content":"hi"}],"user":"`+user+`"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Body.Close() }()
		_, _ = io.Copy(io.Discard, r.Body)
		return r.StatusCode
	}
	eventually(t, 5*time.Second, "网关认得密钥", func() bool { return listModels(t, c.gw, hash.Key) == 200 })
	const phone, mail = "13800001111", "lin@example.com"
	for _, x := range []struct{ key, user string }{{off.Key, "nobody"}, {plain.Key, mail}, {plain.Key, mail}, {plain.Key, ""}, {hash.Key, phone}} {
		if code := send(x.key, x.user); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	if code, b := c.chat(keys["blue"].Key, "blue-svc"); code != 200 {
		t.Fatal(code, b)
	}
	if code, b := uma.play("red-svc"); code != 200 {
		t.Fatal(code, b)
	}
	list := func(x *client, query string, show func(*api.UsageRow) string) (out []string) {
		rows, _ := x.usage(query)
		for i := range rows {
			out = append(out, fmt.Sprintf("%s %d", show(&rows[i]), rows[i].Requests))
		}
		slices.Sort(out)
		return out
	}
	ends := func(r *api.UsageRow) string { return r.KeyName + "/" + r.EndUser }
	secret := wire.HashEndUser(c.s.endUserKey(), phone)
	all := []string{"hash/" + secret + " 1", "plain/ 1", "plain/" + mail + " 2"}
	eventually(t, 10*time.Second, "用量到齐", func() bool { return len(list(a, "step=total&groupBy=key", ends)) == 5 })
	if got := list(a, "groupBy=key,endUser&step=total", ends); !slices.Equal(got, all) {
		t.Errorf("%v", got)
	}
	var plainText int
	if err := c.s.db.QueryRow(t.Context(), `SELECT count(*) FROM end_user_days x WHERE x::text LIKE '%'||$1||'%' OR x::text LIKE '%nobody%'`, phone).Scan(&plainText); err != nil || plainText != 0 {
		t.Errorf("只存哈希的、没有打开的，数据库里不该有原来的值：%d %v", plainText, err)
	}

	t.Run("各种汇总", func(t *testing.T) {
		for _, x := range []struct {
			query string
			show  func(*api.UsageRow) string
			want  []string
		}{
			{"groupBy=key,endUser&step=day", ends, all},
			{"groupBy=endUser&step=total&endUser=" + phone, func(r *api.UsageRow) string { return r.EndUser }, []string{secret + " 1"}}, // 用原来的值查
			{"groupBy=service&step=total&endUser=" + url.QueryEscape(mail), func(r *api.UsageRow) string { return r.Service + r.EndUser }, []string{"red-svc 2"}},
			{"groupBy=user&step=total", func(r *api.UsageRow) string { return r.User + r.KeyName + r.Service }, []string{" 6", "uma 1"}},
			{"groupBy=target&step=total", func(r *api.UsageRow) string { return r.Target + r.Service }, []string{"blue-dep 1", "red-dep 6"}},
			{"groupBy=service,target&step=total&project=red", func(r *api.UsageRow) string { return r.Service + "/" + r.Target }, []string{"red-svc/red-dep 6"}},
			{"groupBy=project&step=total", func(r *api.UsageRow) string { return r.Project }, []string{"blue 1", "red 6"}},
		} {
			if got := list(a, x.query, x.show); !slices.Equal(got, x.want) {
				t.Errorf("%s：%v，应为 %v", x.query, got, x.want)
			}
		}
		for _, q := range []string{"groupBy=color", "step=week", "groupBy=endUser&step=hour", "groupBy=endUser,user", "endUser=x&groupBy=target"} {
			a.fails(http.StatusBadRequest, "GET", "/usage?"+q, nil)
		}
	})
	t.Run("谁看得到", func(t *testing.T) {
		if got := list(pam, "groupBy=key,endUser&step=total", ends); !slices.Equal(got, all) {
			t.Errorf("项目管理员看得到自己项目的：%v", got)
		}
		if got := list(uma, "groupBy=key,endUser&step=total", ends); len(got) != 0 {
			t.Errorf("使用者看不到别人的：%v", got)
		}
		if got := list(uma, "groupBy=service&step=total", func(r *api.UsageRow) string { return r.Service }); !slices.Equal(got, []string{"red-svc 1"}) {
			t.Errorf("%v", got)
		}
		uma.fails(http.StatusForbidden, "GET", "/usage?groupBy=target", nil)
	})
	t.Run("关掉以后不再记", func(t *testing.T) {
		k := plain.ApiKey
		pam.ok("PUT", "/api-keys/"+k.Id, api.ApiKeyInput{Name: k.Name, Version: k.Version}, &k)
		if k.EndUsers != api.EndUsersOff {
			t.Fatal(k.EndUsers)
		}
		before := list(a, "groupBy=key&step=total&key="+k.Id, ends)
		time.Sleep(time.Second) // 等网关收到新的快照
		send(plain.Key, mail)
		eventually(t, 10*time.Second, "记下用量", func() bool { return !slices.Equal(list(a, "groupBy=key&step=total&key="+k.Id, ends), before) })
		if got := list(a, "groupBy=key,endUser&step=total", ends); !slices.Equal(got, all) {
			t.Errorf("%v", got)
		}
	})
}
