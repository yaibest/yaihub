// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// front 是放在 yaihub 前面的网关，用官方镜像启动。
type front struct {
	image, port, health string
	args                []string
	file, config        string // 要放进容器的配置，%[1]s 是上游地址
}

var fronts = map[string]front{
	"litellm": {image: "ghcr.io/berriai/litellm:v1.115.1", port: "4000", health: "/health/liveliness", args: []string{"--config", "/config.yaml"}, file: "/config.yaml", config: `model_list:
  - model_name: qwen
    litellm_params:
      model: openai/qwen
      api_base: %[1]s/v1
      api_key: os.environ/YAIHUB_KEY
      allowed_openai_params: [user]
general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
  forward_client_headers_to_llm_api: true
`},
	"newapi": {image: "calciumion/new-api:v1.0.0-rc.53", port: "3000", health: "/api/status"},
}

func docker(ctx context.Context, args ...string) (string, error) {
	b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s：%w\n%s", args[0], err, b)
	}
	return strings.TrimSpace(string(b)), nil
}

// fromContainer 是从本机的容器里访问网关的地址。
func (s *stack) fromContainer() string {
	return "http://host.docker.internal" + s.url[strings.LastIndex(s.url, ":"):]
}

// between 用 OpenAI 的 SDK 访问前面的网关，再看我们这边记下的用量：每个请求都分得出最终用户。
func between(ctx context.Context, s *stack, kind string, f front) error {
	upstream, master := s.fromContainer(), wire.NewSecret("sk-")
	fmt.Println("启动", f.image)
	id, err := docker(ctx, append([]string{"create", "--rm", "--label", "yaihub.compat=1", "--add-host", "host.docker.internal:host-gateway", "-p", "127.0.0.1::" + f.port,
		"-e", "YAIHUB_KEY=" + s.key, "-e", "LITELLM_MASTER_KEY=" + master, f.image}, f.args...)...)
	if err != nil {
		return err
	}
	id = id[strings.LastIndex(id, "\n")+1:] // 前面可能有拉镜像的输出
	defer func() { _, _ = docker(context.WithoutCancel(ctx), "rm", "-f", id) }()
	if f.file != "" {
		path := filepath.Join(s.dir, filepath.Base(f.file))
		if err := os.WriteFile(path, fmt.Appendf(nil, f.config, upstream), 0o644); err != nil { // 容器里的用户要能读，里面没有密钥
			return err
		}
		if _, err := docker(ctx, "cp", path, id+":"+f.file); err != nil {
			return err
		}
	}
	if _, err := docker(ctx, "start", id); err != nil {
		return err
	}
	addr, err := docker(ctx, "port", id, f.port)
	if err != nil {
		return err
	}
	addr, _, _ = strings.Cut(addr, "\n")
	if err := healthy(ctx, "http://"+addr+f.health); err != nil {
		logs, _ := docker(ctx, "logs", "--tail", "30", id)
		return fmt.Errorf("%s 没有启动成功：%w\n%s", f.image, err, logs)
	}
	if err := python(ctx, s, "between.py", "BETWEEN="+kind, "BETWEEN_URL=http://"+addr, "BETWEEN_KEY="+master, "BETWEEN_UPSTREAM="+upstream); err != nil {
		return err
	}

	if err := s.stop(); err != nil {
		return err
	}
	got, err := s.endUsers()
	if err != nil {
		return err
	}
	if want := map[string]int{"from-body": 7, "from-header": 1}; !maps.Equal(got, want) {
		return fmt.Errorf("按最终用户分的请求数应为 %v，实际是 %v", want, got)
	}
	fmt.Println("通过：每个请求都分得出最终用户")
	return nil
}

func healthy(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		if err != nil {
			return err
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("等了 2 分钟")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// endUsers 从网关写下的用量里数每个最终用户有几个请求。要先停掉网关。
func (s *stack) endUsers() (map[string]int, error) {
	files, err := filepath.Glob(filepath.Join(s.dir, "usage", "*"))
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var batch pb.UsageBatch
		if err := proto.Unmarshal(b, &batch); err != nil {
			return nil, err
		}
		for _, r := range batch.Records {
			out[r.EndUser]++
		}
	}
	return out, nil
}
