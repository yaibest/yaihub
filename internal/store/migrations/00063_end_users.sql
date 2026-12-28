-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 最终用户、缓存命中、推理 token（2-L4）。
ALTER TABLE usage_minutes ADD COLUMN cached_tokens bigint NOT NULL DEFAULT 0, ADD COLUMN reasoning_tokens bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN usage_minutes.cached_tokens IS '输入里命中缓存的，引擎给了才有';
COMMENT ON COLUMN usage_minutes.reasoning_tokens IS '输出里用于推理的，引擎给了才有';

ALTER TABLE api_keys ADD COLUMN end_users text NOT NULL DEFAULT 'off' CHECK (end_users IN ('off', 'plain', 'hash'));
COMMENT ON COLUMN api_keys.end_users IS '要不要按最终用户统计：off 不统计，plain 原样记下，hash 只记哈希';

CREATE TABLE end_user_days (
  day              date NOT NULL,
  key_id           text NOT NULL,
  end_user         text NOT NULL,
  service          text NOT NULL,
  project          text NOT NULL,
  requests         bigint NOT NULL DEFAULT 0,
  input_tokens     bigint NOT NULL DEFAULT 0,
  cached_tokens    bigint NOT NULL DEFAULT 0,
  output_tokens    bigint NOT NULL DEFAULT 0,
  reasoning_tokens bigint NOT NULL DEFAULT 0,
  images           bigint NOT NULL DEFAULT 0,
  errors           bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (key_id, end_user, service, project, day)
) PARTITION BY RANGE (day);
COMMENT ON TABLE end_user_days IS '每把密钥的最终用户每天用了多少，按额度的时区分天，保留 90 天。只有打开了统计的密钥才有';
COMMENT ON COLUMN end_user_days.end_user IS '空表示请求里没有写；\x01 表示一天里超过 1 万个以后、合在一起记的';

CREATE TABLE end_user_counts (
  day    date NOT NULL,
  key_id text NOT NULL,
  named  integer NOT NULL DEFAULT 0,
  PRIMARY KEY (day, key_id)
);
COMMENT ON TABLE end_user_counts IS '每把密钥这一天已经记了多少个不同的最终用户';

-- +goose Down
DROP TABLE end_user_counts, end_user_days;
ALTER TABLE api_keys DROP COLUMN end_users;
ALTER TABLE usage_minutes DROP COLUMN cached_tokens, DROP COLUMN reasoning_tokens;
