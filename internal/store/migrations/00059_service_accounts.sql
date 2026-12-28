-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 服务账号（2-K5）：给程序用的身份。和人放在同一张表里，名字不会重复，审计日志、项目的可见范围都不用另做一套。
ALTER TABLE users ADD COLUMN description text NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN all_projects boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN users.source IS 'local、oidc、ldap；service 是服务账号，不能登录';
COMMENT ON COLUMN users.all_projects IS '能管全部项目，包括以后新建的；只有服务账号用';
COMMENT ON COLUMN project_members.source IS 'manual 由管理员指定；directory 由用户组映射得到，每次登录时更新；service 是服务账号的，只在服务账号里改';

CREATE TABLE service_tokens (
  id           text PRIMARY KEY,
  user_name    text NOT NULL REFERENCES users(name) ON DELETE CASCADE,
  token_hash   text NOT NULL UNIQUE,
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,
  last_used_at timestamptz
);
CREATE INDEX service_tokens_user ON service_tokens (user_name);

-- +goose Down
DROP TABLE service_tokens;
DELETE FROM users WHERE source='service';
ALTER TABLE users DROP COLUMN all_projects;
ALTER TABLE users DROP COLUMN description;
