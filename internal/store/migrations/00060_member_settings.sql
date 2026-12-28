-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 成员在项目里的标记（2-L1）。和 project_members 分开存：用户组带来的成员每次登录都会重建，标记不能跟着丢。
CREATE TABLE member_settings (
  project    text NOT NULL REFERENCES projects(name) ON DELETE CASCADE,
  user_name  text NOT NULL REFERENCES users(name) ON DELETE CASCADE,
  admin      boolean NOT NULL DEFAULT false,
  disabled   boolean NOT NULL DEFAULT false,
  PRIMARY KEY (project, user_name)
);
CREATE INDEX member_settings_user ON member_settings (user_name);
COMMENT ON COLUMN member_settings.admin IS '项目管理员。只对还在项目里的人有效';
COMMENT ON COLUMN member_settings.disabled IS '在这个项目里停用，和移出一样；别的项目不受影响';

-- +goose Down
DROP TABLE member_settings;
UPDATE users SET role='viewer' WHERE role='user';
