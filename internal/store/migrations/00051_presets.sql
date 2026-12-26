-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
CREATE TABLE presets (
  name        text PRIMARY KEY,
  project     text NOT NULL REFERENCES projects(name) ON DELETE CASCADE,
  version     bigint NOT NULL DEFAULT 1,
  spec        jsonb NOT NULL,
  created_by  text NOT NULL DEFAULT '',
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE presets IS '用户存的预设，项目内共用；内置预设在 catalog/presets 里。部署存的是填好的结果，删掉预设不影响部署，所以跟着项目一起删';

-- +goose Down
DROP TABLE presets;
