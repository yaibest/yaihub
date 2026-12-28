// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"maps"
	"slices"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func builtinSpecs(t *testing.T) []*api.EngineVersionSpec {
	t.Helper()
	all, err := Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	var out []*api.EngineVersionSpec
	for i := range all {
		out = append(out, all[i].Spec)
	}
	return out
}

func TestImportCommand(t *testing.T) { // 2-H9
	evs := builtinSpecs(t)
	for name, c := range map[string]struct {
		cmd    string
		engine string
		model  string // 来源:编号@版本
		image  string
		served string
		layout api.Layout
		args   []string
		env    map[string]string
		remote bool
		notes  []string // 每一条里要出现的文字，按顺序
	}{
		"vllm serve": {
			cmd:    "CUDA_VISIBLE_DEVICES=0,1 vllm serve Qwen/Qwen3-8B --port 8001 --host 0.0.0.0 -tp 2 --max-model-len 32768 --enable-prefix-caching --max-logprobs -1 --served-model-name qwen",
			engine: "vllm", model: "huggingface:Qwen/Qwen3-8B@", served: "qwen", layout: api.Layout{Tp: 2},
			args: []string{"--max-model-len=32768", "--enable-prefix-caching", "--max-logprobs=-1"}, notes: []string{"CUDA_VISIBLE_DEVICES"},
		},
		"续行、引号、注释、重定向": {
			cmd: `# 启动
export VLLM_USE_MODELSCOPE=true
$ nohup python3 -m vllm.entrypoints.openai.api_server \ 
    --model=Qwen/Qwen2.5-VL-7B-Instruct --revision v1 \
    --limit-mm-per-prompt '{"image": 4}' --chat-template "a b" --trust-remote-code --mine > vllm.log 2>&1 &
echo ok`,
			engine: "vllm", model: "modelscope:Qwen/Qwen2.5-VL-7B-Instruct@v1", remote: true,
			args: []string{`--limit-mm-per-prompt={"image": 4}`, "--chat-template=a b", "--mine"},
		},
		"docker run，镜像站，挂载里的模型": {
			cmd: `docker run -d --name x --gpus '"device=0,1"' --ipc=host -p 8000:8000 -v /data/models:/models -v ~/.cache/huggingface:/root/.cache/huggingface -v /etc/x:/x:ro \
  -e HF_TOKEN=hf_abc -e OMP_NUM_THREADS=4 --shm-size 8g docker.m.daocloud.io/vllm/vllm-openai:v0.35.0 --model /models/qwen3 --api-key sk-1 --lora-modules a=/l/a b=/l/b`,
			engine: "vllm", model: "local:/data/models/qwen3@", env: map[string]string{"OMP_NUM_THREADS": "4"},
			args: []string{"--lora-modules", "a=/l/a", "b=/l/b"}, notes: []string{"API 密钥", "HF_TOKEN", "/etc/x", "2 张卡"},
		},
		"别的版本的镜像": {
			cmd:    `sudo docker run --rm -it --gpus all vllm/vllm-openai:v0.20.0 Qwen/Qwen3-0.6B`,
			engine: "vllm", model: "huggingface:Qwen/Qwen3-0.6B@", image: "vllm/vllm-openai:v0.20.0", notes: []string{"v0.20.0"},
		},
		"自己的镜像，bash -c": {
			cmd:    `docker run --gpus 1 --new-option reg.corp/ai/my-sglang:1 bash -lc "cd /x && python -m sglang.launch_server --model-path Qwen/Qwen3-8B --tp 2"`,
			engine: "sglang", model: "huggingface:Qwen/Qwen3-8B@", image: "reg.corp/ai/my-sglang:1", layout: api.Layout{Tp: 2}, notes: []string{"my-sglang"},
		},
		"SGLang 官方镜像": {
			cmd:    `docker run lmsysorg/sglang:v1.0.1 python3 -m sglang.launch_server --model-path /m --tensor-parallel-size 4 --context-length 8192`,
			engine: "sglang", model: "local:/m@", layout: api.Layout{Tp: 4}, args: []string{"--context-length=8192"}, notes: []string{"没有把它挂载进来"},
		},
		"vllm-omni serve 不写 --omni 也是它": {
			cmd:    `vllm-omni serve Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice`,
			engine: "vllm-omni", model: "huggingface:Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice@",
		},
		"带着平台固定要写的参数": {
			cmd:    `vllm serve Qwen/Qwen3-8B --enable-prompt-tokens-details`,
			engine: "vllm", model: "huggingface:Qwen/Qwen3-8B@",
		},
		"多了 --omni 就是 vLLM-Omni": {
			cmd:    `vllm serve Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice --omni --port 8091`,
			engine: "vllm-omni", model: "huggingface:Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice@",
		},
		"带着图片引擎的固定参数": {
			cmd:    `vllm serve black-forest-labs/FLUX.2-klein-4B --omni --vae-use-slicing --vae-use-tiling`,
			engine: "vllm-omni-image", model: "huggingface:black-forest-labs/FLUX.2-klein-4B@",
		},
		"模型写在最后": {
			cmd:    `vllm serve --port 8000 --max-num-seqs 16 Qwen/Qwen3-8B`,
			engine: "vllm", model: "huggingface:Qwen/Qwen3-8B@", args: []string{"--max-num-seqs=16"},
		},
		"跨节点和变量": {
			cmd:    "vllm serve ./qwen --nnodes 2 --node-rank 0 --master-addr 10.0.0.1 --max-model-len $LEN\n",
			engine: "vllm", model: "local:./qwen@", args: []string{"--max-model-len=$LEN"}, notes: []string{"--nnodes、--node-rank、--master-addr", "不是绝对路径", "引用了变量"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := ImportCommand(c.cmd, evs)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(m.Model.Source) + ":" + m.Model.Id + "@" + m.Model.Revision; m.Engine.Engine != c.engine || got != c.model || m.Image != c.image || m.Served != c.served || m.Remote != c.remote {
				t.Errorf("引擎 %s，模型 %s，镜像 %q，服务 %q，远程代码 %v", m.Engine.Engine, got, m.Image, m.Served, m.Remote)
			}
			if m.Layout != c.layout {
				t.Errorf("并行布局 %+v，应为 %+v", m.Layout, c.layout)
			}
			if !slices.Equal(m.Args, c.args) {
				t.Errorf("参数 %q，应为 %q", m.Args, c.args)
			}
			if !maps.Equal(m.Env, c.env) {
				t.Errorf("环境变量 %v，应为 %v", m.Env, c.env)
			}
			if len(m.Notes) != len(c.notes) {
				t.Fatalf("说明 %q，应提到 %q", m.Notes, c.notes)
			}
			for i, want := range c.notes {
				if !strings.Contains(m.Notes[i], want) {
					t.Errorf("第 %d 条说明 %q，应提到 %q", i+1, m.Notes[i], want)
				}
			}
			if s := strings.Join(m.Notes, ""); strings.Contains(s, "hf_abc") || strings.Contains(s, "sk-1") {
				t.Errorf("说明里带出了密钥：%s", s)
			}
		})
	}
	for cmd, want := range map[string]string{
		"":                            "没有命令",
		"ollama run qwen3":            "没有认出引擎",
		"docker run -d nginx:latest":  "没有认出引擎",
		"docker run --gpus all":       "没有找到镜像",
		"vllm serve --port 8000":      "没有找到模型",
		`vllm serve Qwen/x --a "没有配对`: "引号没有配对",
	} {
		if _, err := ImportCommand(cmd, evs); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q：得到 %v，应提到 %q", cmd, err, want)
		}
	}
}

func FuzzImportCommand(f *testing.F) {
	f.Add("docker run -e A=b vllm/vllm-openai:v1 --model x")
	f.Add("vllm serve \\\n 'a' --b=\"c\\\"\" 2>&1 | tee x")
	all, err := Builtin().Engines()
	if err != nil {
		f.Fatal(err)
	}
	var evs []*api.EngineVersionSpec
	for i := range all {
		evs = append(evs, all[i].Spec)
	}
	f.Fuzz(func(_ *testing.T, s string) { _, _ = ImportCommand(s, evs) })
}
