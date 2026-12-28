// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	catalogdata "github.com/yaibest/yaihub/catalog"
)

// Files 是一份目录的内容：路径（例如 recipes/llm.yaml）到原文。
type Files map[string]string

// 可以不发版就更新的几类。预设不在内：它决定平台自己怎么推荐，跟着程序走。
const (
	DirEngines    = "engines"
	DirRecipes    = "recipes"
	DirDiagnosis  = "diagnosis"
	DirBenchmarks = "benchmarks"
)

// Dirs 是目录里的几类内容，和它们在界面上的名字。
var Dirs = []struct{ Name, Title string }{{DirEngines, "引擎版本"}, {DirRecipes, "模型配方"}, {DirDiagnosis, "诊断规则"}, {DirBenchmarks, "压测工具"}}

// Builtin 是随程序分发的目录。
func Builtin() Files {
	out := Files{}
	for _, d := range Dirs {
		names, err := fs.Glob(catalogdata.FS, d.Name+"/*.yaml")
		if err != nil {
			panic(err) // 写法固定，不会错
		}
		for _, n := range names {
			b, err := catalogdata.FS.ReadFile(n)
			if err != nil {
				panic(err) // 打包在程序里，不会读不到
			}
			out[n] = string(b)
		}
	}
	return out
}

// Over 用 newer 里有的几类整类替换。某一类没有写，就沿用原来的。
func (f Files) Over(newer Files) Files {
	out := maps.Clone(f)
	for _, d := range Dirs {
		if fresh := newer.In(d.Name); len(fresh) > 0 {
			maps.DeleteFunc(out, func(k, _ string) bool { return path.Dir(k) == d.Name })
			maps.Copy(out, fresh)
		}
	}
	return out
}

// In 是某一类的全部文件。
func (f Files) In(dir string) Files {
	out := Files{}
	for k, v := range f {
		if path.Dir(k) == dir {
			out[k] = v
		}
	}
	return out
}

// Each 按文件名的顺序逐份处理某一类，出错时写明是哪份文件。
func (f Files) Each(dir string, use func(text string) error) error {
	in := f.In(dir)
	for _, k := range slices.Sorted(maps.Keys(in)) {
		if err := use(in[k]); err != nil {
			return fmt.Errorf("%s：%w", k, err)
		}
	}
	return nil
}

// Hash 是内容的摘要。
func (f Files) Hash() string {
	b, _ := json.Marshal(f) // 键会排好序
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Released 是随程序分发的目录最后一次改动的时间，用来和更新来的比新旧。
func Released() (time.Time, error) {
	at, hash, _ := strings.Cut(strings.TrimSpace(catalogdata.Released), " ")
	if hash != Builtin().Hash() {
		return time.Time{}, errors.New("catalog/RELEASED 和目录的内容对不上，请运行 make generate")
	}
	return time.Parse(time.RFC3339, at)
}

// Signed 是发布出去的目录：payload 是 Payload 的 JSON 原文，signature 是对它的 Ed25519 签名（base64）。
type Signed struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// Payload 是签名盖住的内容。
type Payload struct {
	Released time.Time `json:"released"`
	Files    Files     `json:"files"`
}

// Sign 打包并签名。
func Sign(p *Payload, key ed25519.PrivateKey) ([]byte, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Signed{Payload: string(b), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, b))})
}

// ErrSignature 表示签名不对：不是这把私钥签的，或签完以后被改过。
var ErrSignature = errors.New("目录的签名不正确，已拒绝")

// Open 核对签名后读出内容。签名不对时不看里面写了什么。
func Open(data []byte, pub ed25519.PublicKey) (*Payload, error) {
	var s Signed
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("不是签名过的目录：%w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(s.Signature)
	if err != nil || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, []byte(s.Payload), sig) {
		return nil, ErrSignature
	}
	var p Payload
	if err := json.Unmarshal([]byte(s.Payload), &p); err != nil {
		return nil, fmt.Errorf("目录的格式不对：%w", err)
	}
	if p.Released.IsZero() || len(p.Files) == 0 {
		return nil, errors.New("目录里没有发布时间或内容")
	}
	return &p, nil
}
