// SPDX-License-Identifier: Apache-2.0

// Package web 把构建好的控制台打包进程序。
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:console/dist
var dist embed.FS

// Console 返回控制台的静态文件。没有构建过控制台时目录里只有占位文件，页面会提示先构建。
func Console() fs.FS {
	f, err := fs.Sub(dist, "console/dist")
	if err != nil {
		panic(err) // 路径是常量，不会失败
	}
	return f
}
