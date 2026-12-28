// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"log/slog"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
)

// checkTracing 核对追踪的设置。
func checkTracing(ctx context.Context, q store.Querier, t *api.TracingSettings) error {
	if t.Percent < 0 || t.Percent > 100 {
		return invalid("追踪抽多少来记，要在 0 到 100 之间")
	}
	if t.Address = strings.TrimRight(strings.TrimSpace(t.Address), "/"); t.Address != "" {
		if !httpURL(t.Address) {
			return invalid("追踪收集器的地址应以 http:// 或 https:// 开头，例如 http://otel.example.com:4318；4317 是 gRPC 端口，这里要填 HTTP 的")
		}
		if strings.HasSuffix(t.Address, tracesPath) {
			return invalid("追踪收集器的地址不用写 %s，平台会自己加", tracesPath)
		}
	}
	return checkSecret(ctx, q, t.HeaderSecret, "")
}

const tracesPath = "/v1/traces"

// tracing 是发给网关的追踪设置，没有打开时为空。凭据读不出时先不追踪，不能让全部配置都停在旧的上。
func (s *Server) tracing(ctx context.Context, t *api.TracingSettings) *pb.GwTracing {
	if t.Address == "" {
		return nil
	}
	head, err := s.tracingHeader(ctx, t)
	if err != nil {
		slog.Error("读不出追踪用的凭据，先不追踪", "secret", t.HeaderSecret, "err", err)
		return nil
	}
	return &pb.GwTracing{Url: t.Address + tracesPath, Authorization: head, Percent: t.Percent}
}

func (s *Server) tracingHeader(ctx context.Context, t *api.TracingSettings) (string, error) {
	if t.HeaderSecret == "" {
		return "", nil
	}
	_, v, err := s.openSecret(ctx, s.db, t.HeaderSecret)
	return strings.TrimSpace(v), err
}

// testTracing 发一份空的过去，看收集器收不收。发追踪的是网关，它们能不能访问收集器要另外看。
func (s *Server) testTracing(ctx context.Context, t *api.TracingSettings) error {
	head := map[string]string{}
	v, err := s.tracingHeader(ctx, t)
	if err != nil {
		return err
	}
	if v != "" {
		head["Authorization"] = v
	}
	client, err := s.outbound(ctx)
	if err != nil {
		return err
	}
	_, err = post(ctx, client, t.Address+tracesPath, head, map[string]any{"resourceSpans": []any{}})
	return err
}
