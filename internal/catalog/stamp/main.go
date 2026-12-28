// SPDX-License-Identifier: Apache-2.0

// 目录的内容改过时，更新 catalog/RELEASED 里的时间；没改过就不动。由 make generate 运行。
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/yaibest/yaihub/internal/catalog"
)

func main() {
	if _, err := catalog.Released(); err == nil {
		return
	}
	at := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	if err := os.WriteFile("catalog/RELEASED", []byte(at+" "+catalog.Builtin().Hash()+"\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
