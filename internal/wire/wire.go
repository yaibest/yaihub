// SPDX-License-Identifier: Apache-2.0

// Package wire 放控制面、网关、节点代理共用的约定：成员状态、指令参数、标识的算法。
package wire

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// Protocol 是节点代理、网关与控制面之间的协议版本。不兼容的修改才增加。
const Protocol = 1

// MinProtocol 是控制面还能接受的最旧协议版本。
const MinProtocol = 1

// 节点代理上报的成员状态。
const (
	MemberPrepared = "prepared"
	MemberStarting = "starting"
	MemberRunning  = "running"
	MemberStalled  = "stalled"
	MemberStopping = "stopping"
	MemberFailed   = "failed"
	MemberGone     = "gone" // 只在控制面内部使用：上报里没有列出
)

// 引擎容器的标签。
const (
	LabelOwned      = "yaihub"
	LabelKind       = "yaihub.kind" // member、agent、build、check
	LabelDeployment = "yaihub.deployment"
	LabelRevision   = "yaihub.revision"
	LabelReplica    = "yaihub.replica"
	LabelIndex      = "yaihub.replica-index"
	LabelRank       = "yaihub.member"
	LabelGeneration = "yaihub.generation"
	LabelEpoch      = "yaihub.epoch"
	LabelDevices    = "yaihub.devices"
)

// 指令类型。
const (
	CmdConnectivity  = "connectivity"    // 先发一条 partial 结果 ProbeListen，网关反向测试期间保持监听；最终结果是 []CheckResult
	CmdAcceptance    = "acceptance"      // 结果是 []CheckResult；partial 结果的 message 是进度
	CmdCacheVerify   = "cache_verify"    // 参数 CacheArgs
	CmdCacheDelete   = "cache_delete"    // 参数 CacheArgs
	CmdModelImport   = "model_import"    // 参数 ImportArgs
	CmdUpgrade       = "upgrade"         // 参数 ImageArgs
	CmdResolveImage  = "resolve_image"   // 参数 ImageArgs，结果 ImageResult
	CmdRemoveOrphans = "remove_orphans"  // 清掉旧纪元留下的、清单里没有的容器
	CmdLeave         = "leave"           // 参数 LeaveArgs：节点被移除，清掉证书后停止工作
	CmdReadModelMeta = "read_model_meta" // 参数 PathArgs：读节点本地目录里的 config.json，结果是文件原文
)

// CacheArgs 指定一个缓存条目。
type CacheArgs struct {
	ModelID string `json:"modelId"`
}

// ImportArgs 从节点上的目录导入模型。
type ImportArgs struct {
	ModelID   string       `json:"modelId"`
	Path      string       `json:"path"`
	Ref       api.ModelRef `json:"ref"`
	SharedDir string       `json:"sharedDir,omitempty"` // 写进这个共享目录；空表示写进节点自己的缓存
}

// ImageArgs 指定一个镜像。
type ImageArgs struct {
	Image string `json:"image"`
}

// ImageResult 是固定到摘要的镜像。
type ImageResult struct {
	Image string `json:"image"`
}

// PathArgs 指定节点上的目录。
type PathArgs struct {
	Path string `json:"path"`
}

// LeaveArgs 是移除节点的选项。
type LeaveArgs struct {
	CleanCache bool `json:"cleanCache"`
}

// ProbeListen 告诉控制面，节点正在哪里监听网关的反向测试。连上后节点回 "yaihub\n"。
type ProbeListen struct {
	ProbeAddress string `json:"probeAddress"`
}

// HashKey 计算 API 密钥和令牌的哈希。密钥有 256 位随机性，不需要慢哈希。
func HashKey(key string) string {
	s := sha256.Sum256([]byte(key))
	return hex.EncodeToString(s[:])
}

// NewSecret 生成带前缀的随机密钥。
func NewSecret(prefix string) string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// filterTag 区分同一版本的不同文件过滤条件；没有过滤条件时为空。
func filterTag(r api.ModelRef) string {
	if len(r.Include) == 0 && len(r.Exclude) == 0 {
		return ""
	}
	b, _ := json.Marshal([2][]string{r.Include, r.Exclude})
	return "+" + HashKey(string(b))[:8]
}

// DuplicateWeightDirs 是仓库里放同一份权重的其他格式的目录：有 safetensors 时不下载，估算大小时也不算。
var DuplicateWeightDirs = []string{"original", "onnx", "openvino", "coreml", "metal"}

// VariantRe 认出同一份权重的其他精度，例如 model.fp32-00001-of-00002.safetensors。
var VariantRe = regexp.MustCompile(`\.(fp16|bf16|fp32)[-.]`)

// PipelineIndex 说明模型由哪几个组件组成，每个组件一个子目录。图片和视频模型的仓库才有。
const PipelineIndex = "model_index.json"

// PipelineDuplicates 列出组件式仓库里重复的权重：根目录的是合成一个文件的同一份权重，给别的工具用；
// 组件目录里有默认精度的权重时，其他精度也用不到。不是组件式仓库时返回空。
func PipelineDuplicates(paths []string) map[string]bool {
	if !slices.Contains(paths, PipelineIndex) {
		return nil
	}
	plain, out := map[string]bool{}, map[string]bool{}
	for _, p := range paths {
		if strings.HasSuffix(p, ".safetensors") && !VariantRe.MatchString(p) {
			plain[path.Dir(p)] = true
		}
	}
	for _, p := range paths {
		if d := path.Dir(p); strings.HasSuffix(p, ".safetensors") && (d == "." || plain[d] && VariantRe.MatchString(p)) {
			out[p] = true
		}
	}
	return out
}

// ModelID 由来源、名字、版本和文件过滤条件决定。revision 必须已经固定。本地路径不进缓存，返回空。
func ModelID(r api.ModelRef) string {
	if r.Source == api.SourceLocal {
		return ""
	}
	return HashKey(string(r.Source) + "\n" + r.Id + "\n" + r.Revision + filterTag(r))[:16]
}

// ModelDir 是缓存目录下的相对路径。
func ModelDir(r api.ModelRef) string {
	return path.Join(string(r.Source), path.Clean("/"+r.Id), path.Clean("/"+strings.ReplaceAll(r.Revision, "/", "_"))+filterTag(r))
}

// ReplicaID 生成副本标识。
func ReplicaID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
