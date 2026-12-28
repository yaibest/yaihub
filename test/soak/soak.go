// SPDX-License-Identifier: Apache-2.0

// Package soak 给长稳测试用：报告本进程的内存、句柄和协程数，判断它们有没有持续增长。
// 只有加了 -tags soak 的构建才包含它。
package soak

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Stats 是一个进程某一刻占用的资源。
type Stats struct {
	Started    time.Time `json:"started"` // 变了说明进程重启过
	Goroutines int64     `json:"goroutines"`
	LiveHeap   int64     `json:"liveHeap"` // 上一次垃圾回收后还在用的堆，字节
	RSS        int64     `json:"rss"`      // 字节
	FDs        int64     `json:"fds"`
	Threads    int64     `json:"threads"`
}

var started = time.Now()

func init() {
	addr := os.Getenv("YAIHUB_SOAK_LISTEN")
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(read()) })
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		// 健康检查等短命令是同一个程序，可能正好占着端口，所以一直重试。
		for {
			if ln, err := net.Listen("tcp", addr); err == nil {
				_ = srv.Serve(ln)
			}
			time.Sleep(time.Second)
		}
	}()
}

func read() Stats {
	m := []metrics.Sample{{Name: "/sched/goroutines:goroutines"}, {Name: "/gc/heap/live:bytes"}}
	metrics.Read(m)
	s := Stats{Started: started, Goroutines: int64(m[0].Value.Uint64()), LiveHeap: int64(m[1].Value.Uint64())}
	if fds, err := os.ReadDir("/proc/self/fd"); err == nil {
		s.FDs = int64(len(fds)) - 1 // 去掉读目录自己用的那个
	}
	b, _ := os.ReadFile("/proc/self/status")
	for line := range strings.Lines(string(b)) {
		name, value, _ := strings.Cut(line, ":")
		n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(value), " kB"), 10, 64)
		switch name {
		case "VmRSS":
			s.RSS = n << 10
		case "Threads":
			s.Threads = n
		}
	}
	return s
}

// Growth 把按时间排列的数据分成四段，返回每段的中位数。
// 一段比一段高，并且总共涨得超过允许值（至少是开头的一成），才算持续增长。
func Growth(xs []float64, allow float64) (quarters [4]float64, grew bool) {
	n := len(xs) / 4
	if n == 0 {
		return quarters, false
	}
	for i := range quarters {
		q := slices.Sorted(slices.Values(xs[i*n : (i+1)*n]))
		quarters[i] = q[len(q)/2]
	}
	return quarters, slices.IsSorted(quarters[:]) && quarters[3]-quarters[0] > max(allow, quarters[0]/10)
}
