// SPDX-License-Identifier: Apache-2.0

// fake-engine 模拟 vLLM，供没有显卡的开发机和 CI 使用。用法见 README.md。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGUSR1, syscall.SIGUSR2)
	if err := engine.Run(ctx, os.Args[1:], os.Getenv, os.Stdout, sig); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(engine.ExitCode(err)) //nolint:gocritic // 进程即将退出，不需要再取消信号
	}
}
