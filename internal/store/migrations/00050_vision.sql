-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
ALTER TABLE deployments ADD COLUMN vision boolean;
COMMENT ON COLUMN deployments.vision IS '模型能不能看图；空表示不知道，只用来决定界面显示什么';

-- +goose Down
ALTER TABLE deployments DROP COLUMN vision;
