-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 停止和启动部署（2-M5）。副本数、温备和自动扩缩的设置都留着，启动时照原样恢复。
ALTER TABLE deployments ADD COLUMN stopped boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN deployments.stopped IS '用户停掉了它：不运行任何副本，直到再启动';

-- +goose Down
ALTER TABLE deployments DROP COLUMN stopped;
