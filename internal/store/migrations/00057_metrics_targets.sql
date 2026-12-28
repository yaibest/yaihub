-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 网关和控制面的指标端点，Prometheus 服务发现要列出它们（2-K3）。空和 0 表示没有。
ALTER TABLE gateways ADD COLUMN metrics_address text NOT NULL DEFAULT '';
ALTER TABLE controllers ADD COLUMN metrics_port int NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE controllers DROP COLUMN metrics_port;
ALTER TABLE gateways DROP COLUMN metrics_address;
