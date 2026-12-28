-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 定时备份上一次的结果（2-K6）。换主之后，新的主控制面接着它做。
ALTER TABLE cluster ADD COLUMN backup_state jsonb NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE cluster DROP COLUMN backup_state;
