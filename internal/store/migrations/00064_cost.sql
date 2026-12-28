-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 内部成本（2-L5）。单价写在服务的 spec 里，这里存请求当时算好的数，以后改单价不影响。
ALTER TABLE usage_minutes ADD COLUMN cost bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN usage_minutes.cost IS '货币的十亿分之一，按请求当时的单价算好；服务没填单价时是 0';
ALTER TABLE end_user_days ADD COLUMN cost bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN end_user_days.cost IS '货币的十亿分之一';
ALTER TABLE quota_usage ADD COLUMN cost bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN quota_usage.cost IS '货币的十亿分之一';

-- +goose Down
ALTER TABLE quota_usage DROP COLUMN cost;
ALTER TABLE end_user_days DROP COLUMN cost;
ALTER TABLE usage_minutes DROP COLUMN cost;
