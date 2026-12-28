// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
)

var codeBlock = regexp.MustCompile("(?ms)^[ \t]*(?:```|~~~)[^\n]*\n(.*?)^[ \t]*(?:```|~~~)[ \t]*$")

const maxReadmeCommands = 5

// readmeCommands 从模型说明的代码块里找启动命令，由用户选一条。没有官方配方时才用；找不到、读不到都不算错。
func (s *Server) readmeCommands(ctx context.Context, ref api.ModelRef, env api.EnvSettings, revision string) []api.LaunchCandidate {
	if ref.Source != api.SourceHuggingFace && ref.Source != api.SourceModelScope {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	src, err := s.modelSource(ctx, ref, env)
	if err != nil {
		return nil
	}
	p := "/" + escapeRepo(ref.Id) + "/resolve/" + url.PathEscape(cmp.Or(revision, ref.Revision, "main")) + "/README.md"
	if ref.Source == api.SourceModelScope {
		p = "/models" + p
	}
	body, err := s.open(ctx, src, p)
	if err != nil {
		return nil
	}
	defer func() { _ = body.Close() }()
	b, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return nil
	}
	evs, err := s.engineSpecs(ctx)
	if err != nil {
		return nil
	}
	return commandsIn(string(b), evs)
}

// commandsIn 取出一段 Markdown 的代码块里认得出引擎的命令。一个代码块里有几条时，分开列。
func commandsIn(text string, evs []*api.EngineVersionSpec) []api.LaunchCandidate {
	var out []api.LaunchCandidate
	add := func(cmd string) bool {
		cmd = strings.TrimSpace(cmd)
		m, err := catalog.ImportCommand(cmd, evs)
		if err != nil || len(cmd) > 8<<10 {
			return false
		}
		if len(out) < maxReadmeCommands && !slices.ContainsFunc(out, func(c api.LaunchCandidate) bool { return c.Command == cmd }) {
			out = append(out, api.LaunchCandidate{Command: cmd, Engine: m.Engine.Engine})
		}
		return true
	}
	for _, b := range codeBlock.FindAllStringSubmatch(strings.ReplaceAll(text, "\r\n", "\n"), -1) {
		n := 0
		parts := statements(b[1])
		for _, x := range parts {
			if _, err := catalog.ImportCommand(x, evs); err == nil {
				n++
			}
		}
		if n > 1 {
			for _, x := range parts {
				add(x)
			}
			continue
		}
		add(b[1]) // 前面可能设置了环境变量，整块一起看
	}
	return out
}

// statements 把一段脚本按行分开，行尾是反斜杠的接到下一行。
func statements(s string) []string {
	var out []string
	var cur strings.Builder
	for _, l := range strings.Split(s, "\n") {
		cur.WriteString(l + "\n")
		if !strings.HasSuffix(strings.TrimRight(l, " \t"), `\`) {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	return append(out, cur.String())
}
