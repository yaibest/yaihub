-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
CREATE TABLE benchmarks (
  id          text PRIMARY KEY,
  project     text NOT NULL,
  deployment  text NOT NULL DEFAULT '',
  service     text NOT NULL DEFAULT '',
  state       text NOT NULL,
  doc         jsonb NOT NULL,
  timeline    jsonb NOT NULL DEFAULT '[]',
  created_at  timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE benchmarks IS '压测记录。不引用部署和副本：它们删除后结果和时间轴仍可回看';
CREATE INDEX benchmarks_time ON benchmarks (created_at DESC);
-- 同一个对象同时只能有一次压测。
CREATE UNIQUE INDEX benchmarks_active ON benchmarks (deployment, service) WHERE state IN ('pending','preparing','running');

CREATE TABLE capacity_profiles (
  id           text PRIMARY KEY,
  benchmark_id text NOT NULL REFERENCES benchmarks(id) ON DELETE CASCADE,
  config       text NOT NULL,
  device       text NOT NULL,
  shape        text NOT NULL,
  doc          jsonb NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now()
);
COMMENT ON COLUMN capacity_profiles.config IS '模型、引擎版本、镜像和影响性能的启动参数的摘要；和 device、shape 一起组成档案的键';
CREATE INDEX capacity_profiles_config ON capacity_profiles (config, created_at DESC);

-- +goose Down
DROP TABLE capacity_profiles, benchmarks;
