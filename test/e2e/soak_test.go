// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/soak"
)

// 长稳测试的环境变量。
var (
	soakFor, _   = time.ParseDuration(os.Getenv("YAIHUB_SOAK"))              // 总时长，发版前是 72h；不设就跳过
	soakEvery, _ = time.ParseDuration(env("YAIHUB_SOAK_EVERY", "20m"))       // 隔多久注入一次故障
	soakTick, _  = time.ParseDuration(env("YAIHUB_SOAK_SAMPLE", "1m"))       // 隔多久记录一次
	soakRate, _  = strconv.Atoi(env("YAIHUB_SOAK_RATE", "20"))               // 每秒几个请求
	soakOut      = env("YAIHUB_SOAK_OUT", os.TempDir()+"/yaihub-soak.jsonl") // 记录，一行一条
	soakWatch    = strings.Fields(os.Getenv("YAIHUB_SOAK_WATCH"))            // 顺带记录本机上另外几个容器占的内存，只读
)

const (
	soakChat  = "soak-chat"
	soakGroup = "soak-group"
	soakVoice = "soak-voice"
)

// soakLoad 是背景流量：按固定速率混着发几种请求，另有几条实时语音会话，按结果计数。
type soakLoad struct {
	key    string
	client *http.Client
	mu     sync.Mutex
	total  map[string]int64
	failed map[string]int64 // 键是“种类：原因”
}

// 每 20 个请求里各种请求的个数。
var soakMix = strings.Fields("chat stream chat stream group stream chat stream cancel embed chat stream chat stream group messages chat stream cancel stream")

var soakAddr = regexp.MustCompile(`\d+\.\d+\.\d+\.\d+:\d+`)

func (l *soakLoad) record(kind string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total[kind]++
	if err != nil {
		l.failed[kind+"："+soakAddr.ReplaceAllString(err.Error(), "地址")]++
	}
}

func (l *soakLoad) counts() (total, failed map[string]int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.total), maps.Clone(l.failed)
}

func soakSum(m map[string]int64) (n int64) {
	for _, v := range m {
		n += v
	}
	return n
}

func (l *soakLoad) run(ctx context.Context, rate int) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for range 6 {
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := l.session(ctx, time.Minute+rand.N(4*time.Minute)); ctx.Err() == nil {
					l.record("realtime", err)
				}
				time.Sleep(time.Second)
			}
		})
	}
	t := time.NewTicker(time.Second / time.Duration(rate))
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			wg.Go(func() {
				if err := l.send(ctx, soakMix[i%len(soakMix)]); ctx.Err() == nil {
					l.record(soakMix[i%len(soakMix)], err)
				}
			})
		}
	}
}

func (l *soakLoad) send(ctx context.Context, kind string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	model, path := soakChat, "/v1/chat/completions"
	if kind == "group" {
		model = soakGroup
	}
	body := map[string]any{"model": model, "stream": kind == "stream" || kind == "cancel", "messages": []any{map[string]string{"role": "user", "content": strings.Repeat("你好 ", 1+rand.IntN(400))}}}
	switch kind {
	case "embed":
		path, body = "/v1/embeddings", map[string]any{"model": model, "input": "你好"}
	case "messages":
		path = "/v1/messages"
		body["max_tokens"] = 32
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+l.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Do(req)
	if err != nil {
		return errors.Unwrap(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if kind == "cancel" && resp.StatusCode == http.StatusOK { // 调用方收到开头就断开
		_, err = resp.Body.Read(make([]byte, 64))
		return err
	}
	b, err = io.ReadAll(resp.Body)
	switch {
	case err != nil:
		return err
	case resp.StatusCode != http.StatusOK:
		var e struct {
			Error struct{ Code, Type string }
		}
		_ = json.Unmarshal(b, &e)
		return fmt.Errorf("%d %s%s", resp.StatusCode, e.Error.Code, e.Error.Type)
	case kind == "stream" && !bytes.Contains(b, []byte("[DONE]")):
		return errors.New("流没有正常结束")
	}
	return nil
}

// session 是一条持续 hold 这么久的实时语音会话，每秒发一段音频，最后要能收到识别结果。
func (l *soakLoad) session(ctx context.Context, hold time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, hold+time.Minute)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, gateway+"/v1/realtime?model="+soakVoice, &websocket.DialOptions{HTTPClient: l.client, HTTPHeader: http.Header{"Authorization": {"Bearer " + l.key}}})
	if err != nil {
		if resp != nil {
			return fmt.Errorf("会话没有建立 %d", resp.StatusCode)
		}
		return errors.New("会话没有建立")
	}
	defer func() { _ = c.CloseNow() }()
	send := func(s string) error { return c.Write(ctx, websocket.MessageText, []byte(s)) }
	if err := send(`{"type":"session.update","model":"` + soakVoice + `"}`); err != nil {
		return errors.New("会话中断")
	}
	got := make(chan error, 1)
	go func() { // 一直在读，否则不会回应 ping
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				got <- errors.New("会话中断")
				return
			}
			if bytes.Contains(b, []byte("transcription.done")) {
				got <- nil
				return
			}
		}
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	audio := `{"type":"input_audio_buffer.append","audio":"` + strings.Repeat("A", 4096) + `"}`
	for end := time.Now().Add(hold); time.Now().Before(end); {
		select {
		case err := <-got:
			return err
		case <-tick.C:
			_ = send(audio) // 断开时由上面的读返回错误
		}
	}
	_ = send(`{"type":"input_audio_buffer.commit","final":true}`)
	if err := <-got; err != nil {
		return err
	}
	return c.Close(websocket.StatusNormalClosure, "")
}

// check 确认网关跟得上控制面：几个服务都能用，新密钥很快生效，删掉的密钥很快失效。
func (l *soakLoad) check(t *testing.T) {
	t.Helper()
	for kind, call := range map[string]func() error{
		"对话":   func() error { return l.send(t.Context(), "chat") },
		"跨机对话": func() error { return l.send(t.Context(), "group") },
		"实时语音": func() error { return l.session(t.Context(), time.Second) },
	} {
		var err error
		eventually(t, 30*time.Second, kind+"可用", func() bool {
			now := call()
			if now != nil && (err == nil || now.Error() != err.Error()) {
				t.Logf("%s：%v", kind, now)
			}
			err = now
			return err == nil
		})
	}
	status := func(key string) int {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, gateway+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := l.client.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	var k api.ApiKeyCreated
	eventually(t, 30*time.Second, "能建密钥", func() bool { // 数据库重启后要重新选主，这几秒里修改操作返回 503
		code, b, err := call("POST", "/api-keys", api.ApiKeyInput{Name: "soak-check"})
		return err == nil && code < 300 && json.Unmarshal(b, &k) == nil
	})
	eventually(t, 15*time.Second, "新密钥生效", func() bool { return status(k.Key) == http.StatusOK })
	ok(t, "DELETE", "/api-keys/"+k.ApiKey.Id, nil, nil)
	eventually(t, 15*time.Second, "删掉的密钥失效", func() bool { return status(k.Key) == http.StatusUnauthorized })
}

// soakSample 是一条记录：某一刻各进程占用的资源，和从开始到现在的请求数。
type soakSample struct {
	Time       time.Time             `json:"time"`
	Processes  map[string]soak.Stats `json:"processes"`
	Containers map[string]string     `json:"containers,omitempty"` // 整个容器的内存和进程数，包括设备插件和下载器
	Database   int64                 `json:"database,omitempty"`   // 字节
	Total      map[string]int64      `json:"total"`
	Failed     map[string]int64      `json:"failed"`
}

// soakFault 是一次故障注入的记录。
type soakFault struct {
	Time    time.Time        `json:"time"`
	Fault   string           `json:"fault"`
	OK      bool             `json:"ok"`
	Seconds float64          `json:"seconds"` // 从注入到全部恢复
	Failed  map[string]int64 `json:"failed"`  // 期间失败的请求
}

// 不能重启的进程：长稳看的就是它们。
var soakSteady = []string{"server", "gateway", "node1"}

func soakRead(l *soakLoad) soakSample {
	s := soakSample{Time: time.Now(), Processes: map[string]soak.Stats{}, Containers: map[string]string{}}
	for _, p := range []string{"server", "gateway", "node1", "node2"} {
		from, host := "node1", p
		if strings.HasPrefix(p, "node") {
			from, host = p, "127.0.0.1"
			if out, err := trySh(p, "docker stats --no-stream --format '{{.MemUsage}} {{.PIDs}}' yaihub-node"); err == nil {
				s.Containers[p+"/yaihub-node"] = out
			}
		}
		var x soak.Stats
		if out, err := trySh(from, "wget -T 5 -qO- http://"+host+":6061/"); err == nil && json.Unmarshal([]byte(out), &x) == nil {
			s.Processes[p] = x
		}
	}
	if out, err := docker("exec", project+"-postgres-1", "psql", "-U", "yaihub", "-Atc", "SELECT pg_database_size('yaihub')"); err == nil {
		s.Database, _ = strconv.ParseInt(out, 10, 64)
	}
	if len(soakWatch) > 0 {
		out, _ := docker(append([]string{"stats", "--no-stream", "--format", "{{.Name}} {{.MemUsage}} {{.PIDs}}"}, soakWatch...)...)
		for line := range strings.Lines(out) {
			name, use, _ := strings.Cut(strings.TrimSpace(line), " ")
			s.Containers["本机/"+name] = use
		}
	}
	s.Total, s.Failed = l.counts()
	return s
}

// TestSoak 连续运行 YAIHUB_SOAK 这么久：一直有推理流量，每隔一段时间注入一种故障，定时记录资源占用。
// 控制面、网关和 node1 的节点代理全程不重启；要重启节点代理的故障只打在 node2 上。
func TestSoak(t *testing.T) { // 1A-N3
	if soakFor <= 0 {
		t.Skip("用 YAIHUB_SOAK 指定时长，例如 72h")
	}
	out, err := os.OpenFile(soakOut, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	var wmu sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		_, _ = out.Write(append(b, '\n'))
	}

	var g api.GlobalSettings
	ok(t, "GET", "/settings", nil, &g)
	g.ShapeRetentionDays = 1 // 让过期清理在测试期间也发生
	ok(t, "PUT", "/settings", g, nil)
	const env = "\nenv: { FAKE_TOKENS: \"64\" }"
	limits := "stallTimeout: 20s" + env
	chat := deploy(t, soakChat, 4, 1, limits)
	group, voice := &app{t: t, name: soakGroup, key: chat.key}, &app{t: t, name: soakVoice, key: chat.key}
	for a, y := range map[*app]string{
		group: strings.Replace(group.yaml(1, 5, limits), "{ tp: 5 }", "{ tp: 5, pp: 4 }", 1), // 20 张卡，一台放不下
		voice: strings.Replace(voice.yaml(2, 1, "stallTimeout: 1h"+env), "{ layout: { tp: 1 } }", "{ memoryBudget: 20Gi }", 1),
	} { // 假引擎把开着的语音会话算作运行中的请求，真引擎在等音频时不算，所以语音部署不检测卡死
		t.Cleanup(a.remove)
		ok(t, "POST", "/apply", api.ApplyInput{Yaml: y}, nil)
	}
	l := &soakLoad{key: chat.key, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}, total: map[string]int64{}, failed: map[string]int64{}}
	settle := func(t *testing.T) { // 每次故障之后，都要回到完全正常
		for _, n := range []string{soakChat, soakGroup, soakVoice} {
			(&app{t: t, name: n}).running(5 * time.Minute)
		}
		eventually(t, time.Minute, "节点都在线", allOnline)
		l.check(t)
	}
	settle(t)

	ctx, stop := context.WithTimeout(context.Background(), soakFor)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	wg.Go(func() { l.run(ctx, soakRate) })
	var samples []soakSample
	wg.Go(func() {
		tick := time.NewTicker(soakTick)
		defer tick.Stop()
		for {
			s := soakRead(l)
			samples = append(samples, s)
			write(s)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})

	quiet := map[string]int64{} // 不在故障期间的失败
	_, last := l.counts()
	diff := func() map[string]int64 {
		_, now := l.counts()
		d := map[string]int64{}
		for k, v := range now {
			if v > last[k] {
				d[k] = v - last[k]
			}
		}
		last = now
		return d
	}
	signed := time.Now()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
		case <-time.After(soakEvery):
		}
		for k, v := range diff() {
			quiet[k] += v
		}
		if ctx.Err() != nil {
			break
		}
		if time.Since(signed) > 12*time.Hour { // 会话令牌 24 小时过期
			if err := login(); err == nil {
				signed = time.Now()
			}
		}
		f := soakFaults[i%len(soakFaults)]
		start := time.Now()
		passed := t.Run(f.name, func(t *testing.T) {
			f.run(t, l)
			settle(t)
			if f.safe && event(t, "NodeLost", start) {
				t.Error("节点都好好的，却被判成失联")
			}
		})
		took := time.Since(start)
		time.Sleep(5 * time.Second) // 等断开的请求都返回
		lost := diff()
		if f.safe && len(lost) > 0 {
			t.Errorf("%s 时推理不该受影响，却有请求失败：%v", f.name, lost)
			passed = false
		}
		write(soakFault{Time: start, Fault: f.name, OK: passed, Seconds: took.Seconds(), Failed: lost})
	}
	wg.Wait()

	total, failed := l.counts()
	t.Logf("请求 %d 个 %v\n失败 %d 个 %v\n其中不在故障期间的 %d 个 %v", soakSum(total), total, soakSum(failed), failed, soakSum(quiet), quiet)
	if n := soakSum(quiet); n*10000 > soakSum(total) { // 允许万分之一
		t.Errorf("没有注入故障时有 %d 个请求失败", n)
	}
	samples = samples[len(samples)/12:] // 去掉预热
	for _, p := range soakSteady {
		series := map[string][]float64{}
		var begin time.Time
		for _, s := range samples {
			x, seen := s.Processes[p]
			if !seen {
				continue
			}
			if begin.IsZero() {
				begin = x.Started
			}
			if !x.Started.Equal(begin) {
				t.Errorf("%s 在 %s 重启过", p, x.Started)
				begin = x.Started
			}
			series["协程"] = append(series["协程"], float64(x.Goroutines))
			series["句柄"] = append(series["句柄"], float64(x.FDs))
			series["线程"] = append(series["线程"], float64(x.Threads))
			series["存活堆 MiB"] = append(series["存活堆 MiB"], float64(x.LiveHeap)/(1<<20))
			series["常驻内存 MiB"] = append(series["常驻内存 MiB"], float64(x.RSS)/(1<<20))
		}
		for name, allow := range map[string]float64{"协程": 20, "句柄": 20, "线程": 10, "存活堆 MiB": 10, "常驻内存 MiB": 32} {
			q, grew := soak.Growth(series[name], allow)
			t.Logf("%-8s %-10s 四段中位数 %.1f", p, name, q)
			if grew || len(series[name]) < 4 {
				t.Errorf("%s 的%s持续增长，或没有数据：%.1f", p, name, q)
			}
		}
	}
	t.Logf("数据库 %d → %d MiB；完整记录在 %s", samples[0].Database>>20, samples[len(samples)-1].Database>>20, soakOut)
}

var soakFaults = []struct {
	name string
	safe bool // 推理不该受影响：期间一个请求都不能失败，也不能有节点被判失联
	run  func(t *testing.T, l *soakLoad)
}{
	{"结束一个引擎容器", false, func(t *testing.T, _ *soakLoad) {
		a := &app{t: t, name: soakChat}
		m := a.replicas()[0].Members[0]
		sh(t, m.Node, "docker kill "+m.ContainerId)
		time.Sleep(5 * time.Second)
	}},
	{"滚动更新", true, func(t *testing.T, _ *soakLoad) {
		a := &app{t: t, name: soakChat}
		rev := a.get().Revision
		ok(t, "POST", "/apply", api.ApplyInput{Yaml: a.yaml(4, 1, fmt.Sprintf("stallTimeout: 20s\nenv: { FAKE_TOKENS: \"64\" }\nargs: [--max-model-len=%d]", 4096+rev))}, nil)
		eventually(t, 5*time.Minute, "全部换成新修订", func() bool {
			rs := a.replicas()
			return len(rs) == 4 && !slices.ContainsFunc(rs, func(r api.Replica) bool { return r.Revision != rev+1 || r.State != api.ReplicaRunning })
		})
	}},
	{"引擎卡死", false, func(t *testing.T, _ *soakLoad) {
		start := time.Now().Add(-time.Second)
		m := (&app{t: t, name: soakChat}).replicas()[1].Members[0]
		sh(t, m.Node, "docker kill -s USR1 "+m.ContainerId)
		eventually(t, 2*time.Minute, "卡死事件", func() bool { return event(t, "ReplicaStalled", start) })
		time.Sleep(5 * time.Second)
	}},
	{"扩到 6 个再缩回", true, func(t *testing.T, _ *soakLoad) {
		a := &app{t: t, name: soakChat}
		for _, n := range []int{6, 4} {
			ok(t, "POST", "/deployments/"+a.name+"/actions", api.DeploymentAction{Action: api.Scale, Replicas: n}, nil)
			eventually(t, 2*time.Minute, fmt.Sprintf("变成 %d 个", n), func() bool { return len(a.replicas()) == n })
			a.running(2 * time.Minute)
		}
	}},
	{"控制面停住 1 分钟", true, func(t *testing.T, _ *soakLoad) {
		soakPause(t, "server", time.Minute)
	}},
	{"掉卡再恢复", false, func(t *testing.T, _ *soakLoad) {
		a := &app{t: t, name: soakChat}
		m := a.replicas()[2].Members[0]
		gpus(t, m.Node, fmt.Sprintf(`,"devices":{"%d":{"missing":true}}`, m.DeviceIndexes[0]))
		t.Cleanup(func() {
			gpus(t, m.Node, "")
			time.Sleep(15 * time.Second) // 健康检查每 10 秒一次
			ok(t, "POST", "/nodes/"+m.Node+"/devices/"+m.Devices[0]+"/actions", api.DeviceAction{Action: "recover"}, nil)
		})
		eventually(t, 2*time.Minute, "副本换到好的卡", func() bool {
			return !slices.ContainsFunc(a.replicas(), func(r api.Replica) bool {
				return slices.ContainsFunc(r.Members, func(x api.Member) bool { return slices.Contains(x.Devices, m.Devices[0]) })
			})
		})
	}},
	{"node2 失联后迁移再回来", false, func(t *testing.T, _ *soakLoad) {
		soakPause(t, "node2", 150*time.Second)
	}},
	{"设备插件卡住", true, func(t *testing.T, _ *soakLoad) {
		start := time.Now().Add(-time.Second)
		for _, n := range []string{"node1", "node2"} {
			t.Cleanup(func() { gpus(t, n, "") })
			gpus(t, n, `,"hang":["health","metrics","inventory"]`)
		}
		eventually(t, 2*time.Minute, "插件失败事件", func() bool { return event(t, "DevicePluginFailed", start) })
		for _, n := range []string{"node1", "node2"} {
			gpus(t, n, "")
		}
		eventually(t, 2*time.Minute, "插件恢复事件", func() bool { return event(t, "DevicePluginRecovered", start) })
	}},
	{"杀掉 node2 的节点代理", true, func(t *testing.T, _ *soakLoad) {
		sh(t, "node2", "kill -9 $(docker inspect -f '{{.State.Pid}}' yaihub-node)")
		time.Sleep(20 * time.Second)
	}},
	{"数据库重启", true, func(t *testing.T, _ *soakLoad) {
		if out, err := docker("restart", "--timeout", "10", project+"-postgres-1"); err != nil {
			t.Fatal(out)
		}
		eventually(t, time.Minute, "管理接口恢复", allOnline)
	}},
	{"流量突增 1 分钟", true, func(_ *testing.T, l *soakLoad) {
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		l.run(ctx, 10*soakRate)
	}},
	{"重启 node2", false, func(t *testing.T, _ *soakLoad) {
		if out, err := docker("restart", "--timeout", "10", project+"-node2-1"); err != nil {
			t.Fatal(out)
		}
		time.Sleep(20 * time.Second)
	}},
	{"建了又删", true, func(t *testing.T, _ *soakLoad) {
		for i := range 5 {
			t.Run(strconv.Itoa(i), func(t *testing.T) { deploy(t, fmt.Sprintf("soak-tmp-%d", i), 1, 1, "") })
		}
		var ks []api.ApiKey
		ok(t, "GET", "/api-keys", nil, &ks)
		for _, k := range ks {
			if strings.HasPrefix(k.Name, "soak-tmp-") {
				ok(t, "DELETE", "/api-keys/"+k.Id, nil, nil)
			}
		}
	}},
}

// soakPause 冻结一个容器一段时间：进程和内存都还在，但不响应，相当于断网。
func soakPause(t *testing.T, name string, d time.Duration) {
	t.Helper()
	box := project + "-" + name + "-1"
	if out, err := docker("pause", box); err != nil {
		t.Fatal(out)
	}
	t.Cleanup(func() { _, _ = docker("unpause", box) })
	time.Sleep(d)
	if out, err := docker("unpause", box); err != nil {
		t.Fatal(out)
	}
}
