// SPDX-License-Identifier: Apache-2.0

// Package catalogdata 把内置引擎版本、诊断规则、压测工具、模型配方、预设打包进程序，离线也能用。
package catalogdata

import "embed"

//go:embed engines/*.yaml diagnosis/*.yaml benchmarks recipes/*.yaml presets/*.yaml
var FS embed.FS

// UpstreamRecipes 是引擎官方配方的快照，来历和许可证见 upstream/README.md。
const UpstreamRecipes = "upstream/vllm-recipes.json.gz"

//go:embed upstream/vllm-recipes.json.gz
var Upstream []byte
