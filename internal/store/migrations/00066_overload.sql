-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 过载保护和请求优先级（2-M1、2-M2）。最多几个在排队、排多久写在服务的 spec 里。
ALTER TABLE deployments ADD COLUMN max_inflight int NOT NULL DEFAULT 0;
COMMENT ON COLUMN deployments.max_inflight IS '每个副本同时处理几个请求，0 表示不限';
ALTER TABLE api_keys ADD COLUMN priority text NOT NULL DEFAULT 'normal' CHECK (priority IN ('high', 'normal', 'low'));
COMMENT ON COLUMN api_keys.priority IS '请求优先级：排队时谁先处理';
ALTER TABLE usage_minutes ADD COLUMN rejected bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN usage_minutes.rejected IS '因为忙不过来被拒绝的请求数，不算在 errors 里';
ALTER TABLE end_user_days ADD COLUMN rejected bigint NOT NULL DEFAULT 0;
-- 正在拒绝请求的服务，只用来写开始和结束的事件。
CREATE TABLE service_overloads (
    service text PRIMARY KEY REFERENCES services (name) ON DELETE CASCADE ON UPDATE CASCADE,
    since   timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE service_overloads;
ALTER TABLE end_user_days DROP COLUMN rejected;
ALTER TABLE usage_minutes DROP COLUMN rejected;
ALTER TABLE api_keys DROP COLUMN priority;
ALTER TABLE deployments DROP COLUMN max_inflight;
