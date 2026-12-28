// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func TestReadmeCommands(t *testing.T) { // 2-J3
	evs := []*api.EngineVersionSpec{builtinEngine(t, "vllm"), builtinEngine(t, "sglang")}
	text := "# 模型\n先装 `vllm serve` 需要的包：\n```bash\npip install vllm\n```\n\n```shell\nexport OMP_NUM_THREADS=4\nvllm serve o/m \\\n  --max-model-len 8192 \\\n  --x 1\n```\n" +
		"  ```bash\r\n  python -m sglang.launch_server --model-path o/m --tp 2\r\n  ```\n" +
		"~~~\nvllm serve o/m --a 1\nvllm serve o/m --b 2\n~~~\n```python\nprint('vllm serve o/m')\n```\n```\nvllm serve o/m --a 1\n```\n"
	got := commandsIn(text, evs)
	want := []string{"vllm|export OMP_NUM_THREADS=4\nvllm serve o/m \\\n  --max-model-len 8192 \\\n  --x 1", "sglang|python -m sglang.launch_server --model-path o/m --tp 2", "vllm|vllm serve o/m --a 1", "vllm|vllm serve o/m --b 2"}
	if len(got) != len(want) {
		t.Fatalf("得到 %d 条：%+v", len(got), got)
	}
	for i, c := range got {
		if c.Engine+"|"+c.Command != want[i] {
			t.Errorf("第 %d 条：%q，应为 %q", i+1, c.Engine+"|"+c.Command, want[i])
		}
	}
	if out := commandsIn(strings.Repeat("```\nvllm serve o/m --a 1\nvllm serve o/m --a 2\nvllm serve o/m --a 3\n```\n```\nvllm serve o/m --b 1\nvllm serve o/m --b 2\nvllm serve o/m --b 3\n```\n", 2), evs); len(out) != maxReadmeCommands {
		t.Errorf("最多列 %d 条：%d", maxReadmeCommands, len(out))
	}
	// YAIHUB_READMES 指向一个目录时，用里面真实的模型说明核对。
	files, _ := filepath.Glob(filepath.Join(os.Getenv("YAIHUB_READMES"), "*.md"))
	serve := regexp.MustCompile(`(?m)^\s*(\$ )?(vllm serve|python3? -m sglang.launch_server|sglang serve)\s`)
	have, found := 0, 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range codeBlock.FindAllStringSubmatch(string(b), -1) {
			if serve.MatchString(c[1]) {
				n = 1
			}
		}
		if have += n; len(commandsIn(string(b), evs)) > 0 {
			found++
		} else if n > 0 {
			t.Logf("没有认出：%s", f)
		}
	}
	if len(files) > 0 {
		t.Logf("%d 份说明，%d 份写了启动命令，%d 份认得出", len(files), have, found)
	}
}
