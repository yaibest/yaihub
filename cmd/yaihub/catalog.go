// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
)

// updateCatalog 先列出改动，确认后再生效。text 为空时用设置里的远程目录。
func updateCatalog(ctx context.Context, s *session, text string, yes bool) error {
	var r api.CatalogRefreshResult
	if err := s.call(ctx, "POST", "/engines/refresh", api.CatalogRefresh{Catalog: text}, &r); err != nil {
		return err
	}
	if len(r.Changes) == 0 {
		fmt.Println("没有新内容。")
		return nil
	}
	fmt.Fprintf(os.Stderr, "%s 发布的目录：\n", r.Released.Local().Format(time.DateTime))
	for _, c := range r.Changes {
		fmt.Println("  " + c)
	}
	if err := confirm(yes, "更新？已有的部署不受影响"); err != nil {
		return err
	}
	if err := s.call(ctx, "POST", "/engines/refresh", api.CatalogRefresh{Catalog: text, Confirm: r.Digest}, &r); err != nil {
		return err
	}
	fmt.Println("已更新。")
	return nil
}

// catalogKey 读签名用的私钥：先看环境变量，再看文件。create 为真时新建一把。
func catalogKey(file string, create bool) (ed25519.PrivateKey, error) {
	if create {
		pub, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, err
		}
		f, err := os.OpenFile(filepath.Clean(file), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // 不覆盖已有的
		if err != nil {
			return nil, err
		}
		if _, err := fmt.Fprintln(f, base64.StdEncoding.EncodeToString(key.Seed())); err != nil {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "新私钥存进了 %s，请保管好，不要提交到仓库。\n公钥，填进平台的设置：%s\n", file, base64.StdEncoding.EncodeToString(pub))
		return key, f.Close()
	}
	text := os.Getenv("YAIHUB_CATALOG_KEY")
	if text == "" {
		b, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return nil, fmt.Errorf("读不到签名用的私钥：%w。第一次用时加 --new-key 新建一把", err)
		}
		text = string(b)
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("签名用的私钥格式不对")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// readCatalogDir 读出一个目录里的内容，结构和仓库里的 catalog/ 一样。
func readCatalogDir(dir string) (catalog.Files, error) {
	files := catalog.Files{}
	for _, d := range catalog.Dirs {
		names, err := filepath.Glob(filepath.Join(dir, d.Name, "*.yaml"))
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			b, err := os.ReadFile(filepath.Clean(n))
			if err != nil {
				return nil, err
			}
			files[d.Name+"/"+filepath.Base(n)] = string(b)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s 里没有目录的内容", dir)
	}
	return files, nil
}

// checkCatalog 签名前先确认每一份都读得懂。
func checkCatalog(files catalog.Files) error {
	_, engines := files.Engines()
	_, rs := files.Recipes()
	_, rules := files.Rules()
	_, tools := bench.Tools(files)
	return errors.Join(engines, rs, rules, tools)
}

func init() {
	var yes, newKey bool
	var out, from, dir, key string
	sure := func(f *flag.FlagSet) { f.BoolVar(&yes, "yes", false, "不询问，直接更新") }
	register(command{"catalog status", "", "目录和官方配方是哪天的，有没有新内容", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var c api.CatalogStatus
		var u api.UpstreamRecipes
		if err := errors.Join(s.call(ctx, "GET", "/catalog", nil, &c), s.call(ctx, "GET", "/recipes/upstream", nil, &u)); err != nil {
			return err
		}
		table("内容\t日期\t来源\t最近检查\t说明", func(add func(...any)) {
			source, note := "安装包自带", "没有开启远程目录"
			if c.Updated {
				source = "更新来的"
			}
			if c.Enabled {
				note = "没有新内容"
			}
			if len(c.Changes) > 0 {
				note = fmt.Sprintf("有 %d 处新内容，运行 yaihub catalog refresh 查看", len(c.Changes))
			}
			if c.Problem != "" {
				note = c.Problem
			}
			add("引擎版本、模型配方、诊断规则、压测工具", c.Released.Local().Format(time.DateOnly), source, since(c.CheckedAt), note)
			source = "更新来的"
			if u.Snapshot {
				source = "安装包自带"
			}
			add(fmt.Sprintf("引擎官方配方 %d 份", u.Count), u.UpdatedAt.Local().Format(time.DateOnly), source, since(u.CheckedAt), u.Problem)
		})
		return nil
	})})
	register(command{"catalog refresh", "[--yes]", "用设置里的远程目录更新引擎版本、模型配方、诊断规则和压测工具", remote(0, 0, sure, func(ctx context.Context, s *session, _ []string) error {
		return updateCatalog(ctx, s, "", yes)
	})})
	register(command{"catalog import", "<文件> [--yes]", "没有外网时用文件更新目录或官方配方", remote(1, 1, sure, func(ctx context.Context, s *session, p []string) error {
		b, err := os.ReadFile(filepath.Clean(p[0]))
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(b, []byte{0x1f, 0x8b}) { // 官方配方是压缩过的
			return updateCatalog(ctx, s, string(b), yes)
		}
		c, err := recipes.ReadBundle(b)
		if err != nil {
			return fmt.Errorf("读不懂 %s：%w", p[0], err)
		}
		if err := confirm(yes, fmt.Sprintf("换成 %s 取的 %d 份官方配方？已有的部署不受影响", c.Taken.Local().Format(time.DateTime), len(c.Recipes))); err != nil {
			return err
		}
		var u api.UpstreamRecipes
		if err := s.call(ctx, "POST", "/recipes/upstream/import", b, &u); err != nil {
			return err
		}
		fmt.Printf("已更新，现在有 %d 份官方配方。\n", u.Count)
		return nil
	})})
	register(command{"catalog download", "[-o vllm-recipes.json.gz]", "在能上外网的机器上取一份官方配方，拿到内网用 catalog import 导入", func(ctx context.Context, f *flag.FlagSet, args []string) error {
		f.StringVar(&out, "o", filepath.Base(catalogdata.UpstreamRecipes), "输出文件；已经有的话，只下载改过的")
		f.StringVar(&from, "from", recipes.OfficialURL, "官方配方或镜像站的地址")
		if _, err := parse(f, args, 0, 0); err != nil {
			return err
		}
		have := catalogdata.Upstream
		if b, err := os.ReadFile(filepath.Clean(out)); err == nil {
			have = b
		}
		old, err := recipes.ReadBundle(have)
		if err != nil {
			return fmt.Errorf("读现有的 %s 失败：%w", out, err)
		}
		c, r, err := (&recipes.Fetcher{Client: &http.Client{Timeout: time.Minute}, Base: strings.TrimRight(from, "/"), Rate: 10}).Update(ctx, old)
		if r != nil {
			for id, err := range r.Failed {
				fmt.Fprintf(os.Stderr, "  %s：%v\n", id, err)
			}
		}
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := c.Write(&buf); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Clean(out), buf.Bytes(), 0o644); err != nil {
			return err
		}
		fmt.Printf("%s：%d 份，其中新的或改过的 %d 份\n", out, len(c.Recipes), len(r.Changed))
		return nil
	}})
	register(command{"catalog pack", "[--dir 目录] [--key catalog.key] [--new-key] [-o catalog.json]", "把目录打包并签名，发布给各个平台更新用", func(_ context.Context, f *flag.FlagSet, args []string) error {
		f.StringVar(&dir, "dir", "", "打包哪个目录，结构和仓库里的 catalog/ 一样；默认是程序自带的")
		f.StringVar(&key, "key", "catalog.key", "签名用的私钥；也可以放在环境变量 YAIHUB_CATALOG_KEY 里")
		f.BoolVar(&newKey, "new-key", false, "新建一把私钥，存进 --key 指定的文件")
		f.StringVar(&out, "o", "catalog.json", "输出文件")
		if _, err := parse(f, args, 0, 0); err != nil {
			return err
		}
		p := &catalog.Payload{Files: catalog.Builtin(), Released: time.Now().UTC().Truncate(time.Second)}
		var err error
		if dir != "" {
			if p.Files, err = readCatalogDir(dir); err != nil {
				return err
			}
		}
		if p.Files.Hash() == catalog.Builtin().Hash() { // 内容就是自带的，时间也用自带的，装了这个版本的平台不会提示更新
			if p.Released, err = catalog.Released(); err != nil {
				return err
			}
		}
		if err := checkCatalog(p.Files); err != nil {
			return err
		}
		k, err := catalogKey(key, newKey)
		if err != nil {
			return err
		}
		b, err := catalog.Sign(p, k)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Clean(out), b, 0o644); err != nil {
			return err
		}
		fmt.Printf("%s：%d 份文件，%s 发布\n", out, len(p.Files), p.Released.Format(time.DateTime))
		return nil
	}})
}
