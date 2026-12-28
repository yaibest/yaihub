// SPDX-License-Identifier: Apache-2.0

// yaihub 是控制面、网关和命令行。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	_ "golang.org/x/crypto/x509roots/fallback" // 镜像里没有系统证书时，用内置的公共 CA

	"github.com/yaibest/yaihub/internal/version"
)

// command 是一条子命令。name 可以有两级，例如 "node ls"。
type command struct {
	name, args, help string
	run              func(ctx context.Context, fs *flag.FlagSet, args []string) error
}

var commands []command

func register(c ...command) { commands = append(commands, c...) }

// errUsage 表示参数不对，打印用法。
var errUsage = errors.New("参数不对")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "错误："+err.Error())
			os.Exit(1)
		}
	}
}

func dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 || slices.Contains([]string{"help", "-h", "--help"}, args[0]) {
		usage("")
		return nil
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Println("yaihub", version.Version)
		return nil
	}
	for n := min(2, len(args)); n > 0; n-- {
		name := strings.Join(args[:n], " ")
		for _, c := range commands {
			if c.name != name {
				continue
			}
			fs := flag.NewFlagSet("yaihub "+name, flag.ContinueOnError)
			fs.SetOutput(os.Stderr)
			fs.Usage = func() {
				fmt.Fprintf(os.Stderr, "用法：yaihub %s %s\n%s\n", c.name, c.args, c.help)
				fs.PrintDefaults()
			}
			err := c.run(ctx, fs, args[n:])
			if errors.Is(err, errUsage) {
				fs.Usage()
			}
			return err
		}
	}
	usage(args[0])
	return fmt.Errorf("没有命令 %q", strings.Join(args[:min(2, len(args))], " "))
}

func usage(prefix string) {
	fmt.Fprintln(os.Stderr, "yaihub —— 大语言模型、语音识别、语音合成部署平台\n\n命令：")
	for _, c := range commands {
		if prefix == "" || strings.HasPrefix(c.name, prefix+" ") {
			fmt.Fprintf(os.Stderr, "  %-46s %s\n", strings.TrimSpace(c.name+" "+c.args), c.help)
		}
	}
	fmt.Fprintln(os.Stderr, "\n每条命令加 --help 查看参数。")
}

// parse 解析参数。选项可以写在位置参数后面。min、max 是位置参数的个数范围，max 为 -1 表示不限。
func parse(fs *flag.FlagSet, args []string, least, most int) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		if n := len(args) - fs.NArg(); n > 0 && args[n-1] == "--" { // “--”后面的原样留着，例如整条启动命令
			pos = append(pos, fs.Args()...)
			break
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) < least || (most >= 0 && len(pos) > most) {
		return nil, errUsage
	}
	return pos, nil
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
