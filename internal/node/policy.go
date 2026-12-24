// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// Policy 是节点本地的部署策略。它只从本机文件读取，控制面不能修改。
type Policy struct {
	Kind string `json:"kind"`
	// AllowedRegistries 是允许的镜像仓库或仓库前缀，例如 docker.io/vllm。空表示不限。
	AllowedRegistries []string `json:"allowedRegistries"`
	// AllowedHostPaths 是允许挂载的主机目录前缀。空表示除系统目录以外都允许。
	AllowedHostPaths []string `json:"allowedHostPaths"`
	// AllowRemoteCode 为假时，打开了远程代码的部署不能在本节点启动。默认允许。
	AllowRemoteCode *bool `json:"allowRemoteCode"`

	exists bool
}

// PolicyExample 是策略文件的示例。
const PolicyExample = `# 部署策略。只能在本机修改，控制面不能覆盖；修改后对新启动的副本生效。
# 特权模式始终禁止，不需要也不能配置。
kind: NodePolicy
allowedRegistries:          # 允许的镜像仓库或前缀；删掉这一项表示不限
  - docker.io/vllm
  - docker.io/lmsysorg
allowedHostPaths:           # 允许挂载的主机目录；删掉这一项表示除系统目录以外都允许
  - /data/models
allowRemoteCode: false      # 是否允许执行模型仓库里的代码
`

// systemPaths 在任何策略下都不允许挂载进引擎容器。
var systemPaths = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/run", "/sbin", "/sys", "/usr", "/var/run", "/var/lib/docker", "/var/lib/containerd", "/var/lib/kubelet"}

// PolicyError 表示违反了策略。
type PolicyError struct{ Msg string }

func (e *PolicyError) Error() string { return "违反本节点的部署策略：" + e.Msg }

// loadPolicy 读取策略。文件存在但读不懂时返回错误，调用方必须拒绝启动，而不是当作没有策略。
func loadPolicy(file string) (*Policy, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return &Policy{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取部署策略失败：%w", err)
	}
	p := &Policy{exists: true}
	if _, err := yamlx.Decode(b, p); err != nil {
		return nil, fmt.Errorf("部署策略 %s 有错误，修正之前不启动新副本：%w", file, err)
	}
	return p, nil
}

func (p *Policy) checkImage(ref string) error {
	if len(p.AllowedRegistries) == 0 {
		return nil
	}
	repo, err := launch.RepoName(ref)
	if err != nil {
		return err
	}
	for _, a := range p.AllowedRegistries {
		if launch.Under(repo, strings.TrimSuffix(a, "/*")) {
			return nil
		}
	}
	return &PolicyError{fmt.Sprintf("镜像 %s 不在允许的镜像仓库（allowedRegistries）里", repo)}
}

// checkHostPath 检查要挂载的主机目录。dataDir 里除模型缓存外的内容（证书、凭据）始终禁止。
func (p *Policy) checkHostPath(dir, dataDir string) error {
	if !path.IsAbs(dir) || path.Clean(dir) != dir || dir == "/" {
		return &PolicyError{fmt.Sprintf("主机目录 %q 必须是规范的绝对路径，且不能是根目录", dir)}
	}
	if launch.Under(dir, dataDir) && !launch.Under(dir, path.Join(dataDir, "models")) || launch.Under(dataDir, dir) {
		return &PolicyError{fmt.Sprintf("主机目录 %s 包含节点代理的证书和凭据，不能挂载", dir)}
	}
	for _, s := range systemPaths {
		if launch.Under(dir, s) || launch.Under(s, dir) {
			return &PolicyError{fmt.Sprintf("主机目录 %s 是系统目录，不能挂载", dir)}
		}
	}
	if len(p.AllowedHostPaths) == 0 {
		return nil
	}
	for _, a := range p.AllowedHostPaths {
		if launch.Under(dir, a) {
			return nil
		}
	}
	return &PolicyError{fmt.Sprintf("主机目录 %s 不在允许的目录（allowedHostPaths）里", dir)}
}

func (p *Policy) checkRemoteCode(on bool) error {
	if on && p.AllowRemoteCode != nil && !*p.AllowRemoteCode {
		return &PolicyError{"本节点不允许执行模型仓库里的代码（allowRemoteCode）"}
	}
	return nil
}
