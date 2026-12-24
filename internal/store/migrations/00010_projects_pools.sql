-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
CREATE TABLE projects (
  name         text PRIMARY KEY,
  version      bigint NOT NULL DEFAULT 1,
  description  text NOT NULL DEFAULT '',
  device_quota int NOT NULL DEFAULT 0,
  pools        text[] NOT NULL DEFAULT '{}',
  rpm          bigint NOT NULL DEFAULT 0,
  tpm          bigint NOT NULL DEFAULT 0,
  max_sessions int NOT NULL DEFAULT 0,
  max_inflight int NOT NULL DEFAULT 0,
  created_at   timestamptz NOT NULL DEFAULT now(),
  updated_at   timestamptz NOT NULL DEFAULT now()
);
COMMENT ON COLUMN projects.device_quota IS '卡数配额，0 表示不限';
COMMENT ON COLUMN projects.pools IS '允许使用的资源池，空表示全部';
INSERT INTO projects (name, description) VALUES ('default', '默认项目');

CREATE TABLE project_members (
  project    text NOT NULL REFERENCES projects(name) ON DELETE CASCADE,
  user_name  text NOT NULL REFERENCES users(name) ON DELETE CASCADE,
  source     text NOT NULL DEFAULT 'manual',
  PRIMARY KEY (project, user_name, source)
);
COMMENT ON COLUMN project_members.source IS 'manual 由管理员指定；directory 由用户组映射得到，每次登录时更新';
CREATE INDEX project_members_user ON project_members (user_name);
-- 升级前大家都能看到全部对象，升级后都在默认项目里，看到的不变。
INSERT INTO project_members (project, user_name) SELECT 'default', name FROM users WHERE role<>'admin';

CREATE TABLE pools (
  name            text PRIMARY KEY,
  version         bigint NOT NULL DEFAULT 1,
  description     text NOT NULL DEFAULT '',
  settings        jsonb NOT NULL DEFAULT '{}',
  gateway_address text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now()
);
INSERT INTO pools (name, description) VALUES ('default', '默认资源池');

ALTER TABLE deployments ADD COLUMN project text NOT NULL DEFAULT 'default' REFERENCES projects(name);
ALTER TABLE services    ADD COLUMN project text NOT NULL DEFAULT 'default' REFERENCES projects(name);
ALTER TABLE api_keys    ADD COLUMN project text NOT NULL DEFAULT 'default' REFERENCES projects(name);
ALTER TABLE secrets     ADD COLUMN project text NOT NULL DEFAULT 'default' REFERENCES projects(name);
ALTER TABLE nodes       ADD COLUMN pool text NOT NULL DEFAULT 'default' REFERENCES pools(name);
ALTER TABLE gateways    ADD COLUMN pool text NOT NULL DEFAULT '';
COMMENT ON COLUMN gateways.pool IS '空表示共用网关，服务全部资源池';

ALTER TABLE events ADD COLUMN project text NOT NULL DEFAULT '';
COMMENT ON COLUMN events.project IS '空表示集群事件，所有人可见；- 表示查不到归属，只有管理员可见';
UPDATE events SET project='default' WHERE split_part(object,'/',1) IN ('deployment','service','api-key','secret');

-- +goose Down
ALTER TABLE events DROP COLUMN project;
ALTER TABLE gateways DROP COLUMN pool;
ALTER TABLE nodes DROP COLUMN pool;
ALTER TABLE secrets DROP COLUMN project;
ALTER TABLE api_keys DROP COLUMN project;
ALTER TABLE services DROP COLUMN project;
ALTER TABLE deployments DROP COLUMN project;
DROP TABLE pools, project_members, projects;
