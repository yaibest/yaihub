-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 推送改为按渠道名登记；企业微信等机器人的地址本身就是密钥，不能存在这里。
DROP TABLE webhook_deliveries;
CREATE TABLE deliveries (
  id         bigserial PRIMARY KEY,
  event_id   bigint NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  channel    text NOT NULL,
  attempts   int NOT NULL DEFAULT 0,
  next_at    timestamptz NOT NULL DEFAULT now(),
  done       boolean NOT NULL DEFAULT false,
  last_error text NOT NULL DEFAULT ''
);
CREATE INDEX deliveries_pending ON deliveries (next_at) WHERE NOT done;

-- 日志外送的进度。写成功后才前移，所以可能重复，不会漏。
CREATE TABLE ship_cursors (
  sink       text NOT NULL,
  stream     text NOT NULL,
  last_id    bigint NOT NULL,
  skipped    bigint NOT NULL DEFAULT 0,
  last_error text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (sink, stream)
);

-- 旧的 webhook 设置改名为推送渠道，没有名字的按顺序补一个。
UPDATE cluster SET settings=(settings - 'webhooks') || jsonb_build_object('channels', (
  SELECT jsonb_agg(h || jsonb_build_object('type','webhook','name', CASE WHEN coalesce(h->>'name','')='' THEN 'webhook' ELSE h->>'name' END || CASE WHEN i>1 THEN '-'||i ELSE '' END) ORDER BY i)
  FROM jsonb_array_elements(settings->'webhooks') WITH ORDINALITY AS x(h,i)))
WHERE jsonb_typeof(settings->'webhooks')='array' AND jsonb_array_length(settings->'webhooks')>0;
UPDATE cluster SET settings=settings-'webhooks';

-- +goose Down
UPDATE cluster SET settings=settings-'channels'-'logSinks';
DROP TABLE ship_cursors;
DROP TABLE deliveries;
CREATE TABLE webhook_deliveries (
  id         bigserial PRIMARY KEY,
  event_id   bigint NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  url        text NOT NULL,
  attempts   int NOT NULL DEFAULT 0,
  next_at    timestamptz NOT NULL DEFAULT now(),
  done       boolean NOT NULL DEFAULT false,
  last_error text NOT NULL DEFAULT ''
);
CREATE INDEX webhook_pending ON webhook_deliveries (next_at) WHERE NOT done;
