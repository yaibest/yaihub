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

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

func main() {
	server := flag.String("server", "127.0.0.1:8080", "控制面地址")
	fp := flag.String("ca-sha256", "", "CA 指纹")
	devices := flag.Int("devices", 8, "每台几张卡")
	prefix := flag.String("prefix", "gpu", "节点名前缀")
	model := flag.String("card", "", "NVIDIA 卡的型号，例如 NVIDIA H200；不写就是假卡，只能跑假引擎")
	memory := flag.Int64("card-memory", 80, "--card 每张卡的显存（GiB）")
	compute := flag.String("card-compute", "9.0", "--card 的算力架构")
	flag.Parse()
	var card *api.Device
	if *model != "" {
		card = &api.Device{Vendor: "nvidia", Model: *model, MemoryBytes: *memory << 30, ComputeCapability: *compute}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	for i, tok := range flag.Args() { // 每个参数是一个加入令牌
		n, err := simnode.Join(ctx, simnode.Config{Server: *server, Fingerprint: *fp, Token: tok, Name: fmt.Sprintf("%s-%02d", *prefix, i+1), Devices: *devices, Card: card, Engines: true, Metrics: true, Download: 5 * time.Second, Start: 3 * time.Second})
		if err != nil {
			log.Fatal(err)
		}
		n.Start()
		defer n.Kill()
		log.Printf("%s-%02d 已加入", *prefix, i+1)
	}
	<-ctx.Done()
}
