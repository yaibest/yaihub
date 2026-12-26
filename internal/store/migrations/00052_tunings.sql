-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
CREATE TABLE tunings (
  id          text PRIMARY KEY,
  project     text NOT NULL,
  deployment  text NOT NULL,
  state       text NOT NULL,
  doc         jsonb NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE tunings IS '自动调优记录。不引用部署：部署删除后结果仍可回看';
CREATE INDEX tunings_time ON tunings (created_at DESC);
-- 同一个部署同时只能有一次调优。
CREATE UNIQUE INDEX tunings_active ON tunings (deployment) WHERE state IN ('pending','preparing','running');

-- +goose Down
DROP TABLE tunings;
