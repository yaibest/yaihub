// SPDX-License-Identifier: Apache-2.0

// Package catalogdata 把内置引擎版本、诊断规则、压测工具、模型配方打包进程序，离线也能用。
package catalogdata

import "embed"

//go:embed engines/*.yaml diagnosis/*.yaml benchmarks recipes/*.yaml
var FS embed.FS
