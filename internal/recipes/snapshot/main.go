// SPDX-License-Identifier: Apache-2.0

// 取一份官方配方的快照，放进安装包。发版前运行：make recipes-snapshot
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	catalogdata "github.com/yaibest/yaihub/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
)

func main() {
	from := flag.String("from", recipes.OfficialURL, "官方配方或镜像站的地址")
	to := flag.String("o", "catalog/"+catalogdata.UpstreamRecipes, "输出文件")
	flag.Parse()
	if err := run(*from, *to); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(from, to string) error {
	have := map[string]recipes.Entry{}
	tags := map[string]string{}
	if b, err := os.ReadFile(to); err == nil {
		old, err := recipes.ReadBundle(b)
		if err != nil {
			return fmt.Errorf("读现有的快照失败：%w", err)
		}
		for _, e := range old.Recipes {
			have[e.ID], tags[e.ID] = e, e.ETag
		}
	}
	f := &recipes.Fetcher{Client: &http.Client{Timeout: time.Minute}, Base: from, Rate: 10}
	r, err := f.Fetch(context.Background(), tags)
	if err != nil {
		return err
	}
	if r.Stopped != nil {
		return r.Stopped
	}
	for id, err := range r.Failed {
		fmt.Printf("  %s：%v\n", id, err)
	}
	if len(r.Failed)*20 > len(r.IDs) {
		return fmt.Errorf("%d 份里有 %d 份取不到或读不懂，不更新快照", len(r.IDs), len(r.Failed))
	}
	for _, e := range r.Changed {
		have[e.ID] = e
	}
	out := recipes.Bundle{Source: recipes.OfficialURL, License: "Apache-2.0", Taken: time.Now().UTC().Truncate(time.Second), Hardware: r.Hardware}
	for _, id := range r.IDs {
		if e, ok := have[id]; ok {
			out.Recipes = append(out.Recipes, e)
		}
	}
	slices.SortFunc(out.Recipes, func(a, b recipes.Entry) int { return strings.Compare(a.ID, b.ID) })
	w, err := os.Create(to)
	if err != nil {
		return err
	}
	if err := out.Write(w); err != nil {
		return err
	}
	raw, _ := json.Marshal(out.Recipes)
	fmt.Printf("%d 份，新的或改过的 %d 份，展开后 %.1f MB\n", len(out.Recipes), len(r.Changed), float64(len(raw))/1e6)
	return w.Close()
}
