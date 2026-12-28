-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 自动扩缩（2-M4）。副本数仍然在 replicas 里，由主控制面按它调整。
ALTER TABLE deployments ADD COLUMN autoscale jsonb;
COMMENT ON COLUMN deployments.autoscale IS '自动扩缩的上下限、每个副本处理几个和时间表；空表示没有打开';

-- +goose Down
ALTER TABLE deployments DROP COLUMN autoscale;
