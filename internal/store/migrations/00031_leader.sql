-- SPDX-License-Identifier: Apache-2.0
-- 控制面多实例：选主与防脑裂。
-- +goose Up
ALTER TABLE cluster ADD COLUMN fencing    bigint NOT NULL DEFAULT 0;
ALTER TABLE cluster ADD COLUMN leader_url text   NOT NULL DEFAULT '';
COMMENT ON COLUMN cluster.fencing IS '防脑裂令牌，每次换主加大';
CREATE TABLE controllers (
  url       text PRIMARY KEY,
  last_seen timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE controllers;
ALTER TABLE cluster DROP COLUMN leader_url;
ALTER TABLE cluster DROP COLUMN fencing;
