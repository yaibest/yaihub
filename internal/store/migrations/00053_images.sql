-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
ALTER TABLE usage_minutes ADD COLUMN images bigint NOT NULL DEFAULT 0;
ALTER TABLE api_keys ADD COLUMN ipm bigint NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN ipm bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN usage_minutes.images IS '成功的请求要求生成的图片张数';
COMMENT ON COLUMN api_keys.ipm IS '每分钟图片张数，0 表示不限';
COMMENT ON COLUMN projects.ipm IS '每分钟图片张数，0 表示不限';

-- +goose Down
ALTER TABLE usage_minutes DROP COLUMN images;
ALTER TABLE api_keys DROP COLUMN ipm;
ALTER TABLE projects DROP COLUMN ipm;
