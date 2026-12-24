-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
ALTER TABLE users ADD COLUMN source text NOT NULL DEFAULT 'local';
ALTER TABLE users ADD COLUMN subject text NOT NULL DEFAULT '';
COMMENT ON COLUMN users.source IS 'local、oidc、ldap';
COMMENT ON COLUMN users.subject IS '外部身份的唯一标识，改名后仍能对上同一个人';
CREATE UNIQUE INDEX users_subject ON users (source, subject) WHERE source<>'local';

-- 单点登录的中间状态，几分钟内有效，只能用一次。
CREATE TABLE login_flows (
  id_hash    text PRIMARY KEY,
  kind       text NOT NULL,
  data       jsonb NOT NULL,
  expires_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE login_flows;
DROP INDEX users_subject;
DELETE FROM users WHERE source<>'local';
ALTER TABLE users DROP COLUMN subject;
ALTER TABLE users DROP COLUMN source;
