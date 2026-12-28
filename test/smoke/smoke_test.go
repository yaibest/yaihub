// SPDX-License-Identifier: Apache-2.0

//go:build smoke

// 冒烟测试：在一台空着的机器上，用离线安装包按正式的步骤装一套，每个内置的引擎版本部署一个小模型、
// 调用、删掉，最后卸载。每晚在真机上跑，见 docs/dev/nightly.md。
//
// 它也在没有外网的 dind 里跑（test/e2e/offline.sh）：YAIHUB_SMOKE_FAKE=1 时用假的卡和假引擎，
// 模型从本地目录导入。
package smoke

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	password = "yaihub-smoke-1"
	nodeDir  = "/var/lib/yaihub" // 加入命令里写的，卸载时只留下载好的模型和编译缓存
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

var (
	pkg     = os.Getenv("YAIHUB_SMOKE_PACKAGE") // 离线安装包
	dir     = env("YAIHUB_SMOKE_DIR", "/var/tmp/yaihub-smoke")
	address = os.Getenv("YAIHUB_SMOKE_ADDRESS") // 不写时由安装脚本自己找
	source  = env("YAIHUB_SMOKE_SOURCE", string(api.SourceModelScope))
	only    = os.Getenv("YAIHUB_SMOKE_ENGINES") // 只测这几个，逗号分隔
	fake    = os.Getenv("YAIHUB_SMOKE_FAKE") != ""
	hc      = &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // 刚装好的，证书是平台自己签的
)

// engine 是一个引擎用什么小模型测、怎么调用。
type engine struct {
	model, args string
	call        func(m *machine, key, service string)
}

var engines = map[string]engine{
	"vllm":            {model: "Qwen/Qwen3-0.6B", call: chat},
	"sglang":          {model: "Qwen/Qwen3-0.6B", call: chat},
	"vllm-omni":       {model: "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice", call: speech},
	"vllm-omni-image": {model: "black-forest-labs/FLUX.2-klein-4B", args: `args: ['--default-sampling-params={"0":{"num_inference_steps":4}}']`, call: image},
	"fake":            {call: chat},
}

func TestSmoke(t *testing.T) {
	if pkg == "" {
		t.Fatal("用 YAIHUB_SMOKE_PACKAGE 写明离线安装包在哪里")
	}
	m := &machine{t: t}
	m.idle()
	t.Cleanup(m.uninstall)
	m.install()
	m.join()
	for _, v := range m.versions() {
		t.Run(v.Engine+"-"+v.Name, func(t *testing.T) { (&machine{t: t, token: m.token, server: m.server, gateway: m.gateway}).try(v) })
	}
}

// machine 是正在测的这台机器。
type machine struct {
	t               *testing.T
	token           string
	server, gateway string
}

// private 是不能写进输出的：运行记录在公开仓库里，谁都看得到。
var private = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b|yk-[A-Za-z0-9_-]+|GPU-[0-9a-f-]{36}|--token \S+|(初始密码：|password=)\S+`)

func hide(s string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		s = strings.ReplaceAll(s, h, "<主机名>")
	}
	return private.ReplaceAllString(s, "<略>")
}

func (m *machine) fail(format string, args ...any) {
	m.t.Helper()
	m.t.Fatal(hide(fmt.Sprintf(format, args...)))
}

func (m *machine) step(format string, args ...any) {
	m.t.Helper()
	m.t.Log(time.Now().Format("15:04:05 ") + hide(fmt.Sprintf(format, args...)))
}

func run(d time.Duration, in, script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", script)
	c.Dir, c.Stdin, c.Env = dir, strings.NewReader(in), append(os.Environ(), "YAIHUB_CONFIG="+filepath.Join(dir, "login.json"))
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (m *machine) sh(script string) string { m.t.Helper(); return m.shIn("", script) }
func (m *machine) shIn(in, script string) string {
	m.t.Helper()
	out, err := run(15*time.Minute, in, script)
	if err != nil {
		m.fail("%s：%v\n%s", script, err, out)
	}
	return out
}

func (m *machine) wait(d time.Duration, what string, done func() bool) time.Duration {
	m.t.Helper()
	start := time.Now()
	for !done() {
		if time.Since(start) > d {
			m.fail("等了 %s，还没有%s", d, what)
		}
		time.Sleep(time.Second)
	}
	return time.Since(start).Round(time.Second)
}

func (m *machine) api(method, path string, in, out any) {
	m.t.Helper()
	b, _ := json.Marshal(in)
	if in == nil {
		b = nil
	}
	code, _, got := m.request(method, m.server+"/api/v1"+path, m.token, b)
	if code >= 300 && (method != "DELETE" || code != 404) {
		m.fail("%s %s：%d %s", method, path, code, got)
	}
	if out != nil {
		if err := json.Unmarshal(got, out); err != nil {
			m.fail("%s %s：%v", method, path, err)
		}
	}
}

func (m *machine) request(method, url, key string, body []byte) (int, http.Header, []byte) {
	m.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, bytes.NewReader(body))
	if err != nil {
		m.fail("%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := hc.Do(req)
	if err != nil {
		return 599, nil, []byte(err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 599, nil, []byte(err.Error())
	}
	return resp.StatusCode, resp.Header, b
}

const containers = `docker ps -aq --filter label=` + wire.LabelReplica

// others 列出这台机器上不是冒烟测试装的 yaihub：节点名、安装目录、部署名，有一样对不上就不是。
const others = `{
	docker inspect -f '{{.Name}} {{json .Args}}' yaihub-node | grep -v '"--name","smoke"'
	docker inspect -f '{{.Name}} {{index .Config.Labels "com.docker.compose.project.working_dir"}}/' yaihub-server-1 yaihub-gateway-1 yaihub-postgres-1 | grep -vF " $PWD/pkg/"
	docker ps -a --filter label=` + wire.LabelReplica + ` --format '{{.Names}} {{.Label "` + wire.LabelDeployment + `"}}' | grep -v ' smoke-'
} 2>/dev/null || true`

// idle 确认机器空着。上一次没清理干净的先清理掉；别人装的 yaihub、别人在用的卡都不碰，直接不测。
func (m *machine) idle() {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.fail("%v", err)
	}
	if out := m.sh(others); out != "" { // 名字不打印出来，那是别人的
		m.fail("这台机器上有别人装的 yaihub，不能在上面测，用 docker ps -a 看是哪些")
	}
	if _, err := os.Stat(filepath.Join(dir, "running")); err == nil {
		m.step("上一次没有清理干净，先清理")
		m.uninstall()
	}
	if !fake {
		if used := usedMemory(m); used > 1024 {
			m.fail("加速卡上有别的程序在用，占了 %d MiB，今晚没有测", used)
		}
	}
	m.sh("touch running")
}

// usedMemory 是用得最多的那张卡用了多少显存，MiB。
func usedMemory(m *machine) int {
	m.t.Helper()
	most := 0
	for _, s := range strings.Fields(m.sh("nvidia-smi --query-gpu=memory.used --format=csv,noheader,nounits")) {
		n, err := strconv.Atoi(s)
		if err != nil {
			m.fail("读不出显存用了多少：%s", s)
		}
		most = max(most, n)
	}
	return most
}

func (m *machine) install() {
	m.sh("rm -rf pkg && mkdir pkg && tar xf '" + pkg + "' -C pkg --strip-components 1 && cd pkg && sha256sum -c SHA256SUMS")
	args := ""
	if address != "" {
		args = " --address " + address
	}
	out := m.sh("cd pkg && ./install.sh --offline images/control.tar.gz" + args)
	get := func(re string) string {
		x := regexp.MustCompile(re).FindStringSubmatch(out)
		if x == nil {
			m.fail("安装脚本没有打印 %s：\n%s", re, out)
		}
		return x[1]
	}
	m.server = get(`控制台：(\S+)`)
	m.gateway = strings.Replace(strings.Replace(m.server, "https:", "http:", 1), ":8080", ":8000", 1)
	m.shIn(get(`初始密码：([^（\s]+)`)+"\n"+password+"\n"+password+"\n", "pkg/yaihub login "+m.server+" --ca-sha256 "+get(`CA 指纹：(\w+)`))
	var r api.LoginResult
	m.api("POST", "/login", map[string]string{"username": "admin", "password": password}, &r)
	m.token = r.Token
	m.step("控制节点装好了")
}

func (m *machine) join() {
	m.sh("docker load -q -i pkg/images/node.tar.gz")
	cmd := m.sh("pkg/yaihub node add 2>/dev/null")
	if fake {
		cmd = strings.Replace(cmd, "--gpus all", "", 1) + " --min-disk-gb 1"
		m.sh(`mkdir -p ` + nodeDir + ` && echo '{"vendor":"fake","count":2}' > ` + nodeDir + `/fake.json && docker load -q -i pkg/images/engines.tar`)
	}
	m.sh(cmd + " --name smoke")
	took := m.wait(3*time.Minute, "上线", func() bool {
		var ns []api.Node
		m.api("GET", "/nodes", nil, &ns)
		return len(ns) == 1 && ns[0].State == api.NodeOnline && len(ns[0].Devices) > 0
	})
	m.step("节点上线，用了 %s", took)
	if fake { // 假引擎没有随平台发布，要自己加；没有外网，模型从目录导入
		m.sh(`mkdir -p model && echo '{"architectures":["Demo"],"model_type":"demo"}' > model/config.json && head -c 1048576 /dev/zero > model/model.safetensors
			pkg/yaihub apply --yes -f "$YAIHUB_SMOKE_ENGINE" && pkg/yaihub model import "$PWD/model" --node smoke --name org/demo --revision v1`)
	}
}

// versions 是要测的引擎版本：随平台发布的全部都测，新加的不会漏。
func (m *machine) versions() (out []api.EngineVersion) {
	var es []api.Engine
	m.api("GET", "/engines", nil, &es)
	for _, e := range es {
		var vs []api.EngineVersion
		m.api("GET", "/engines/"+e.Name+"/versions", nil, &vs)
		for _, v := range vs {
			if v.Builtin != fake && (only == "" || slices.Contains(strings.Split(only, ","), v.Engine)) {
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		m.fail("没有要测的引擎")
	}
	return out
}

// try 部署一个小模型，调用，再删掉，看显存有没有还回来。
func (m *machine) try(v api.EngineVersion) {
	e, ok := engines[v.Engine]
	if !ok {
		m.fail("还没有写怎么测 %s，请在 test/smoke 里加上", v.Engine)
	}
	name := "smoke-" + v.Engine
	model := fmt.Sprintf("{ source: %s, id: %s }", source, e.model)
	if fake {
		model = "{ source: imported, id: org/demo, revision: v1 }"
	}
	yaml := fmt.Sprintf("kind: Deployment\nname: %[1]s\nmodel: %[2]s\nengine: %[3]s\nengineVersion: %[4]s\nreplicas: 1\nstartupTimeout: 30m\nresources: { layout: { tp: 1 } }\n%[5]s\n---\nkind: Service\nname: %[1]s\ntargets: [{ deployment: %[1]s, weight: 100 }]\n",
		name, model, v.Engine, v.Name, e.args)
	m.t.Cleanup(func() { m.remove(name) })
	m.shIn(yaml, "pkg/yaihub apply --yes -f -")
	var d api.Deployment
	took := m.wait(100*time.Minute, "就绪", func() bool { // 第一次要下载镜像和模型
		m.api("GET", "/deployments/"+name, nil, &d)
		if d.State == api.DepFailed {
			var rs []api.Replica
			m.api("GET", "/deployments/"+name+"/replicas", nil, &rs)
			b, _ := json.MarshalIndent(rs, "", " ")
			m.fail("启动失败：%s\n%s", d.Message, b)
		}
		return d.State == api.DepRunning && d.Ready == 1
	})
	m.step("%s 就绪，用了 %s", name, took)
	key := regexp.MustCompile(`yk-[A-Za-z0-9_-]+`).FindString(m.sh("pkg/yaihub key create " + name))
	e.call(m, key, name)
}

func (m *machine) remove(name string) {
	m.api("DELETE", "/services/"+name, nil, nil)
	m.api("DELETE", "/deployments/"+name, nil, nil)
	m.wait(3*time.Minute, "停掉容器", func() bool { return m.sh(containers) == "" })
	if !fake {
		m.wait(time.Minute, "把显存还回来", func() bool { return usedMemory(m) < 1024 })
	}
}

// infer 经网关调用一次。密钥刚建好、副本刚就绪时，网关可能还没收到，等一等。
func (m *machine) infer(key, service, path string, in map[string]any) []byte {
	m.t.Helper()
	in["model"] = service
	b, _ := json.Marshal(in)
	var code int
	var head http.Header
	var out []byte
	m.wait(30*time.Second, "可以经网关调用", func() bool {
		code, head, out = m.request("POST", m.gateway+path, key, b)
		return code != 401 && code != 503 && code != 599
	})
	if code != 200 || head.Get("X-Yaihub-Target") == "" {
		m.fail("%s 返回 %d，由 %q 处理：%s", path, code, head.Get("X-Yaihub-Target"), out)
	}
	return out
}

func chat(m *machine, key, service string) {
	in := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "用一句话介绍你自己"}}, "max_tokens": 64}
	var r struct {
		Choices []struct {
			Message struct{ Content, Reasoning string }
		}
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		}
	}
	out := m.infer(key, service, "/v1/chat/completions", in)
	if err := json.Unmarshal(out, &r); err != nil || len(r.Choices) != 1 || r.Choices[0].Message.Content+r.Choices[0].Message.Reasoning == "" || r.Usage.Prompt == 0 || r.Usage.Completion == 0 {
		m.fail("回答不对：%v %s", err, out)
	}
	in["stream"] = true
	if s := string(m.infer(key, service, "/v1/chat/completions", in)); strings.Count(s, "data: {") < 3 || !strings.Contains(s, "data: [DONE]") {
		m.fail("流式的回答不对：%s", s)
	}
	m.step("%s 会回答，输出 %d 个 token；流式也可以", service, r.Usage.Completion)
}

func speech(m *machine, key, service string) {
	out := m.infer(key, service, "/v1/audio/speech", map[string]any{"input": "您好，请问有什么可以帮您？", "voice": "vivian", "response_format": "wav"})
	if !bytes.HasPrefix(out, []byte("RIFF")) || len(out) < 20_000 {
		m.fail("合成的不是声音：%d 字节，%.200q", len(out), out)
	}
	m.step("%s 会说话，%d KB", service, len(out)/1024)
}

func image(m *machine, key, service string) {
	var r struct {
		Data []struct {
			B64 []byte `json:"b64_json"`
		}
	}
	out := m.infer(key, service, "/v1/images/generations", map[string]any{"prompt": "雪地里的一只红狐狸", "size": "512x512"})
	if err := json.Unmarshal(out, &r); err != nil || len(r.Data) != 1 || !bytes.HasPrefix(r.Data[0].B64, []byte("\x89PNG")) || len(r.Data[0].B64) < 20_000 {
		m.fail("生成的不是图片：%v %.200s", err, out)
	}
	m.step("%s 会画图，%d KB", service, len(r.Data[0].B64)/1024)
}

// uninstall 清理干净，只留下载好的模型和编译缓存，下一次不用再下载。失败时先把日志留在机器上，不传出去。
func (m *machine) uninstall() {
	if m.t.Failed() {
		logs := filepath.Join(dir, "logs", time.Now().Format("20060102-150405"))
		_, _ = run(time.Minute, "", "mkdir -p "+logs+" && docker logs yaihub-node > "+logs+"/node.log 2>&1; docker compose -p yaihub logs --no-color > "+logs+"/control.log 2>&1; ls -dt logs/* | tail -n +8 | xargs rm -rf")
		m.t.Log("日志留在这台机器的 " + logs)
		if fake { // 机器马上就没了
			out, _ := run(time.Minute, "", "tail -n 30 "+logs+"/*.log")
			m.t.Log(hide(out))
		}
	}
	out, err := run(10*time.Minute, "", `set -e
		image=$(docker inspect -f '{{.Config.Image}}' yaihub-node 2>/dev/null || true)
		docker rm -f yaihub-node >/dev/null 2>&1 || true
		`+containers+` | xargs -r docker rm -f >/dev/null
		[ ! -f pkg/.env ] || (cd pkg && docker compose down --timeout 5 >/dev/null 2>&1)
		if [ -n "$image" ]; then # 里面的文件是 root 的，用容器删
			docker run --rm --entrypoint sh -v `+nodeDir+`:/node -v "$PWD":/work "$image" -c 'cd /node && for f in * .[!.]*; do case $f in models|engine-cache) ;; *) rm -rf "./$f" ;; esac; done; rm -rf /work/pkg /work/model'
		fi
		rm -rf pkg model login.json running`)
	if err != nil {
		m.t.Error(hide(fmt.Sprintf("没有清理干净：%v\n%s", err, out)))
	}
}
