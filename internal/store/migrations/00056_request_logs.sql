-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 失败的和慢的请求，见 docs/design/19-observability.md。没有提示词和回答。按天分区，保留 7 天，分区由控制面创建和删除。
CREATE TABLE request_logs (
  seq           bigserial NOT NULL,
  time          timestamptz NOT NULL,
  id            text NOT NULL,
  key_id        text NOT NULL,
  service       text NOT NULL,
  model         text NOT NULL,
  endpoint      text NOT NULL,
  gateway       text NOT NULL,
  deployment    text NOT NULL,
  replica_id    text NOT NULL,
  replica_index int NOT NULL,
  attempts      int NOT NULL,
  status        int NOT NULL,
  code          text NOT NULL,
  stage         text NOT NULL,
  stages        jsonb NOT NULL,
  ttft_ms       double precision NOT NULL,
  latency_ms    double precision NOT NULL,
  input_tokens  bigint NOT NULL,
  output_tokens bigint NOT NULL,
  stream        boolean NOT NULL
) PARTITION BY RANGE (time);
CREATE INDEX request_logs_time ON request_logs (time DESC);
CREATE INDEX request_logs_id ON request_logs (id);
CREATE INDEX request_logs_seq ON request_logs (seq);
COMMENT ON TABLE request_logs IS '失败的和慢的请求';
COMMENT ON COLUMN request_logs.seq IS '日志外送的进度用的编号';
COMMENT ON COLUMN request_logs.key_id IS '空表示密钥不对';
COMMENT ON COLUMN request_logs.model IS '请求里写的服务名，找不到这个服务时才有';
COMMENT ON COLUMN request_logs.code IS '错误代码；空表示成功，只是慢';
COMMENT ON COLUMN request_logs.stages IS '每一步用了多少毫秒';
CREATE TABLE request_omitted (
  minute  timestamptz NOT NULL,
  key_id  text NOT NULL,
  failed  bigint NOT NULL,
  slow    bigint NOT NULL,
  PRIMARY KEY (minute, key_id)
);
COMMENT ON TABLE request_omitted IS '超过每分钟上限、只计了数的失败的和慢的请求';

-- +goose Down
DROP TABLE request_omitted, request_logs;
