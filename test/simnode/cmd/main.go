// SPDX-License-Identifier: Apache-2.0

// 起一批模拟节点，不需要 Docker 和显卡，用于开发控制台。用法见 docs/dev/README.md。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/yaibest/yaihub/test/simnode"
)

func main() {
	server := flag.String("server", "127.0.0.1:8080", "控制面地址")
	fp := flag.String("ca-sha256", "", "CA 指纹")
	devices := flag.Int("devices", 8, "每台几张卡")
	prefix := flag.String("prefix", "gpu", "节点名前缀")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	for i, tok := range flag.Args() { // 每个参数是一个加入令牌
		n, err := simnode.Join(ctx, simnode.Config{Server: *server, Fingerprint: *fp, Token: tok, Name: fmt.Sprintf("%s-%02d", *prefix, i+1), Devices: *devices, Engines: true, Metrics: true, Download: 5 * time.Second, Start: 3 * time.Second})
		if err != nil {
			log.Fatal(err)
		}
		n.Start()
		defer n.Kill()
		log.Printf("%s-%02d 已加入", *prefix, i+1)
	}
	<-ctx.Done()
}
