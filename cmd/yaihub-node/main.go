// SPDX-License-Identifier: Apache-2.0

// yaihub-node 是节点代理。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/yaibest/yaihub/internal/node"
	"github.com/yaibest/yaihub/internal/version"
)

const usage = `用法：yaihub-node [命令] [参数]

命令：
  run             加入集群（首次）并运行，省略命令时就是它
  join            只加入集群，不运行
  check           只做接入前检查（也可以写成 preflight）
  policy-example  打印部署策略文件的示例
  version         打印版本号

参数：
`

func main() {
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := dispatch(ctx, cmd, args)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "错误："+err.Error())
		os.Exit(1)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func dispatch(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "version":
		fmt.Println(version.Version)
		return nil
	case "policy-example":
		fmt.Print(node.PolicyExample)
		return nil
	case "host-helper": // 由节点代理自己在一次性容器里调用
		return node.HostHelper(ctx, args, os.Stdout)
	case "run", "join", "check", "preflight":
	default:
		return fmt.Errorf("未知的命令 %q；用 --help 查看用法", cmd)
	}
	var o node.Options
	fs := flag.NewFlagSet("yaihub-node", flag.ContinueOnError)
	fs.Usage = func() { _, _ = fmt.Fprint(fs.Output(), usage); fs.PrintDefaults() }
	fs.StringVar(&o.Server, "server", os.Getenv("YAIHUB_SERVER"), "控制面地址，例如 https://10.0.0.1:8080；有多个实例时用逗号分隔")
	fs.StringVar(&o.Token, "token", os.Getenv("YAIHUB_TOKEN"), "一次性加入令牌；加入之后不再使用")
	fs.StringVar(&o.CASHA256, "ca-sha256", os.Getenv("YAIHUB_CA_SHA256"), "控制面 CA 的指纹")
	fs.StringVar(&o.Name, "name", "", "节点名，默认是主机名（大写会转成小写）")
	fs.StringVar(&o.DataDir, "data-dir", "/var/lib/yaihub", "数据目录；主机和容器里的路径必须相同")
	fs.StringVar(&o.Plugin, "device-plugin", env("YAIHUB_DEVICE_PLUGIN", "nvidia"), "设备插件的名字或可执行文件路径")
	fs.StringVar(&o.DataAddress, "data-address", "", "网关访问副本用的本机地址，默认自动选择")
	fs.StringVar(&o.MetricsListen, "metrics-listen", ":19091", "Prometheus 指标端点的监听地址")
	fs.StringVar(&o.HelperPython, "helper-python", env("YAIHUB_HELPER_PYTHON", "/opt/yaihub/venvs/downloader/bin/python"), "下载器的 Python")
	fs.StringVar(&o.HelperDir, "helper-dir", env("YAIHUB_HELPER_DIR", "/opt/yaihub/helpers"), "下载脚本所在目录")
	fs.StringVar(&o.CommTestImage, "comm-test-image", os.Getenv("YAIHUB_COMM_TEST_IMAGE"), "通信测试用的镜像；设置里的 commTestImage 优先")
	fs.IntVar(&o.MinDiskGB, "min-disk-gb", 50, "接入前检查要求的最小可用空间（GiB）")
	fs.StringVar(&o.ReplicaPorts, "replica-ports", "", "本节点的推理端口区间，例如 21000-22999；只在加入时使用，之后在节点设置里改")
	fs.StringVar(&o.DistPorts, "dist-ports", "", "本节点的分布式端口区间，用法同上")
	fs.BoolVar(&o.SkipPreflight, "skip-preflight", false, "跳过接入前检查，不建议使用")
	fs.BoolVar(&o.NoFirewall, "insecure-no-firewall", false, "不设置主机防火墙，引擎端口对外暴露；只用于测试")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数 %q", fs.Args())
	}
	a, err := node.New(o)
	if err != nil {
		return err
	}
	defer a.Close()
	if cmd == "check" || cmd == "preflight" {
		return check(ctx, a)
	}
	if !a.Joined() {
		if o.SkipPreflight {
			slog.Warn("!!! 已跳过接入前检查：驱动、防火墙、磁盘等问题要到启动副本时才会暴露 !!!")
		} else if err := check(ctx, a); err != nil {
			return pause(ctx, fmt.Errorf("%w，还没有加入。修好主机上的问题后会自动重试；要改加入命令时，先运行 docker rm -f yaihub-node，再执行改好的命令，令牌仍然有效", err))
		}
	}
	if err := a.EnsureJoined(ctx); err != nil {
		return pause(ctx, err)
	}
	if cmd == "join" {
		return nil
	}
	if o.NoFirewall {
		slog.Warn("!!! 没有设置主机防火墙：任何人都能直接访问引擎端口 !!!")
	}
	slog.Info("节点代理启动", "version", version.Version)
	err = a.Run(ctx)
	if ctx.Err() == nil && a.HandingOver() {
		select {} // 正在交接给新版本，由升级流程结束进程
	}
	return err
}

// pause 在失败后稍等再退出，避免 Docker 飞快地反复重启。
func pause(ctx context.Context, err error) error {
	fmt.Fprintln(os.Stderr, "错误："+err.Error())
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
	return err
}

func check(ctx context.Context, a *node.Agent) error {
	bad := 0
	for _, c := range a.Preflight(ctx) {
		mark := "通过"
		switch {
		case c.Skipped:
			mark = "跳过"
		case !c.Ok:
			mark = "失败"
			bad++
		}
		fmt.Printf("[%s] %s：%s\n", mark, c.Name, c.Message)
		if mark == "失败" && c.Fix != "" {
			fmt.Printf("       怎么修：%s\n", c.Fix)
		}
	}
	if bad > 0 {
		return fmt.Errorf("接入前检查有 %d 项没有通过", bad)
	}
	return nil
}
