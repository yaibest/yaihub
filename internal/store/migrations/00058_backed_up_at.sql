-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 上次备份成功的时间，用来发现很久没有备份（2-K4）。空表示从来没有备份过。
ALTER TABLE cluster ADD COLUMN backed_up_at timestamptz;

-- +goose Down
ALTER TABLE cluster DROP COLUMN backed_up_at;
