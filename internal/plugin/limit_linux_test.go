// SPDX-License-Identifier: Apache-2.0

// 竞态检测器自己就要占很多地址空间，会先撞上限，所以带 -race 时不编译；CI 另外单独跑一次。
//go:build !race

package plugin

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 子进程超过内存上限就退出，不影响父进程；没超过时照常工作。
func TestLimitMemory(t *testing.T) {
	if os.Getenv("YAIHUB_TEST_ALLOC") != "" {
		_, _ = os.Stdin.Read(make([]byte, 1)) // 等父进程设好上限
		n := 64 << 20
		if os.Getenv("YAIHUB_TEST_ALLOC") == "big" {
			n = 1 << 30
		}
		b := make([]byte, n)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		return
	}
	for size, ok := range map[string]bool{"small": true, "big": false} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLimitMemory$")
		cmd.Env = append(os.Environ(), "YAIHUB_TEST_ALLOC="+size)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if err := limitMemory(cmd.Process.Pid, 512<<20); err != nil {
			t.Fatal(err)
		}
		_, _ = in.Write([]byte("x"))
		if err := cmd.Wait(); (err == nil) != ok {
			t.Errorf("%s：%v %.300s", size, err, out.String())
		}
	}
}
