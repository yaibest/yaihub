// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/distribution/reference"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
)

// Under 判断 p 是否等于 dir 或在它下面。
func Under(p, dir string) bool {
	dir = strings.TrimSuffix(path.Clean(dir), "/")
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// Normalize 补全镜像地址：vllm/x:v1 → docker.io/vllm/x:v1。
func Normalize(ref string) (string, error) {
	n, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", fmt.Errorf("镜像地址 %q 不合法：%w", ref, err)
	}
	return reference.TagNameOnly(n).String(), nil
}

// RepoName 返回不带标签和摘要的完整仓库名。
func RepoName(ref string) (string, error) {
	n, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", fmt.Errorf("镜像地址 %q 不合法：%w", ref, err)
	}
	return n.Name(), nil
}

// RewriteImage 按最长的匹配前缀改写镜像地址；没有匹配时原样返回。
func RewriteImage(ref string, rules []api.ImageRewrite) (string, error) {
	full, err := Normalize(ref)
	if err != nil {
		return "", err
	}
	repo, err := RepoName(ref)
	if err != nil {
		return "", err
	}
	best := -1
	var from string
	for i, r := range rules {
		f := strings.TrimSuffix(strings.TrimSuffix(r.From, "*"), "/")
		if Under(repo, f) && (best < 0 || len(f) > len(from)) {
			best, from = i, f
		}
	}
	if best < 0 {
		return ref, nil
	}
	to := strings.TrimSuffix(strings.TrimSuffix(rules[best].To, "*"), "/")
	out := to + strings.TrimPrefix(full, from)
	if _, err := reference.ParseNormalizedNamed(out); err != nil {
		return "", fmt.Errorf("镜像 %s 按规则 %s → %s 改写后不合法：%w", ref, rules[best].From, rules[best].To, err)
	}
	return out, nil
}

// RegistryHost 返回镜像所在的仓库地址。
func RegistryHost(ref string) string {
	n, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ""
	}
	return reference.Domain(n)
}

// CleanRegistry 把凭据里填写的仓库地址统一成主机名（可带端口）。
func CleanRegistry(s string) string {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	host, _, _ := strings.Cut(s, "/")
	switch host {
	case "index.docker.io", "registry-1.docker.io", "hub.docker.com":
		return "docker.io"
	}
	return host
}

// RegistryAuth 按仓库地址找凭据。settings 里列出的优先，同一地址只用第一个。
func RegistryAuth(ref string, prefer []string, secrets map[string]*pb.SecretValue) *pb.SecretValue {
	host := RegistryHost(ref)
	for _, n := range prefer {
		if s := secrets[n]; s != nil && s.Type == string(api.SecretRegistry) && CleanRegistry(s.Registry) == host {
			return s
		}
	}
	for _, n := range catalog.SortedKeys(secrets) {
		if s := secrets[n]; s.Type == string(api.SecretRegistry) && CleanRegistry(s.Registry) == host {
			return s
		}
	}
	return nil
}

var (
	// 必须用 == 写明版本号。
	pipRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(\[[A-Za-z0-9._,-]+\])?==[A-Za-z0-9][A-Za-z0-9.+!_-]*$`)
	aptRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]*(=[A-Za-z0-9][A-Za-z0-9.+:~-]*)?$`)
	urlRe = regexp.MustCompile(`^https?://[A-Za-z0-9._~:/@%+-]+$`)
)

// DerivedRepo 是派生镜像的仓库名。
const DerivedRepo = "yaihub/derived"

// Derived 描述一个派生镜像。
type Derived struct {
	Ref, Dockerfile, Base string
}

// DeriveImage 生成构建文件和按内容命名的镜像名。
// 所有内容都先校验字符集，才拼进构建文件，不会被当成命令执行。
func DeriveImage(base, user string, x api.Extras, pipIndex string) (*Derived, error) {
	if x.PipIndex != "" {
		pipIndex = x.PipIndex
	}
	for _, p := range x.Pip {
		if !pipRe.MatchString(p) {
			return nil, fmt.Errorf("额外依赖 %q 不合法：必须写成 包名==版本号", p)
		}
	}
	for _, p := range x.Apt {
		if !aptRe.MatchString(p) {
			return nil, fmt.Errorf("系统软件 %q 不合法：应为 包名 或 包名=版本号", p)
		}
	}
	index := ""
	if pipIndex != "" && len(x.Pip) > 0 {
		if u, err := url.Parse(pipIndex); err != nil || u.User != nil || !urlRe.MatchString(pipIndex) {
			return nil, errors.New("安装源 pipIndex 不合法：应为 http 或 https 地址，且不能带用户名密码")
		}
		index = " --index-url " + pipIndex
	}
	if strings.ContainsAny(base+user, " \t\r\n\"'$\\") {
		return nil, fmt.Errorf("基础镜像 %q 或它的用户 %q 含有不支持的字符", base, user)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "FROM %s\nUSER root\n", base)
	if len(x.Apt) > 0 {
		fmt.Fprintf(&b, "RUN apt-get update \\\n && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends %s \\\n && rm -rf /var/lib/apt/lists/*\n", strings.Join(x.Apt, " "))
	}
	if len(x.Pip) > 0 {
		pk := strings.Join(x.Pip, " ")
		fmt.Fprintf(&b, "RUN if command -v uv >/dev/null 2>&1; then uv pip install --system --no-cache%s %s; \\\n else python3 -m pip install --no-cache-dir%s %s; fi\n", index, pk, index, pk)
	}
	if user != "" {
		fmt.Fprintf(&b, "USER %s\n", user)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return &Derived{Ref: DerivedRepo + ":" + hex.EncodeToString(sum[:])[:24], Dockerfile: b.String(), Base: base}, nil
}

// HasExtras 判断是否需要派生镜像。
func HasExtras(x api.Extras) bool { return len(x.Pip)+len(x.Apt) > 0 }
