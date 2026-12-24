-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
CREATE TABLE cluster (
  id            int PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  epoch         bigint NOT NULL,
  settings      jsonb  NOT NULL DEFAULT '{"version":1,"env":{}}',
  created_at    timestamptz NOT NULL DEFAULT now()
);
COMMENT ON COLUMN cluster.epoch IS '集群纪元号，从备份恢复后改变';

CREATE TABLE users (
  name          text PRIMARY KEY,
  role          text NOT NULL,
  password_hash text NOT NULL,
  must_change   boolean NOT NULL DEFAULT false,
  disabled      boolean NOT NULL DEFAULT false,
  created_at    timestamptz NOT NULL DEFAULT now(),
  last_login_at timestamptz
);
CREATE TABLE sessions (
  token_hash  text PRIMARY KEY,
  user_name   text NOT NULL REFERENCES users(name) ON DELETE CASCADE,
  expires_at  timestamptz NOT NULL
);

CREATE TABLE node_tokens (
  token_hash  text PRIMARY KEY,
  created_by  text NOT NULL,
  expires_at  timestamptz NOT NULL,
  used_at     timestamptz,
  used_by     text
);
CREATE TABLE nodes (
  name             text PRIMARY KEY,
  version          bigint NOT NULL DEFAULT 1,
  cert_serial      text NOT NULL,
  cert_serial_prev text NOT NULL DEFAULT '',
  state            text NOT NULL DEFAULT 'lost',
  cordoned         boolean NOT NULL DEFAULT false,
  draining         boolean NOT NULL DEFAULT false,
  maintenance      boolean NOT NULL DEFAULT false,
  labels           jsonb NOT NULL DEFAULT '{}',
  settings         jsonb NOT NULL DEFAULT '{}',
  data_address     text NOT NULL DEFAULT '',
  data_address_override text NOT NULL DEFAULT '',
  agent_version    text NOT NULL DEFAULT '',
  inventory        jsonb NOT NULL DEFAULT '{}',
  images           jsonb NOT NULL DEFAULT '[]',
  connectivity     jsonb NOT NULL DEFAULT '[]',
  connectivity_at  timestamptz,
  acceptance       jsonb NOT NULL DEFAULT '[]',
  acceptance_at    timestamptz,
  busy             text NOT NULL DEFAULT '',
  last_seen        timestamptz,
  lost_at          timestamptz,
  migrate_after    timestamptz,
  manifest_version bigint NOT NULL DEFAULT 0,
  created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE devices (
  node          text NOT NULL REFERENCES nodes(name) ON DELETE CASCADE,
  uuid          text NOT NULL,
  idx           int  NOT NULL,
  info          jsonb NOT NULL,
  health        text NOT NULL,
  health_reason text NOT NULL DEFAULT '',
  manual_fault  boolean NOT NULL DEFAULT false,
  missing       boolean NOT NULL DEFAULT false,
  PRIMARY KEY (node, uuid)
);
COMMENT ON COLUMN devices.manual_fault IS '故障标记：打上之后不再分配，直到管理员手动恢复';

CREATE TABLE models (
  id          text PRIMARY KEY,
  source      text NOT NULL,
  name        text NOT NULL,
  revision    text NOT NULL,
  ref         jsonb NOT NULL,
  size_bytes  bigint NOT NULL DEFAULT 0,
  files       jsonb NOT NULL DEFAULT '[]',
  mirror      text NOT NULL DEFAULT '',
  hints       jsonb NOT NULL DEFAULT '{}',
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE cache_entries (
  node         text NOT NULL REFERENCES nodes(name) ON DELETE CASCADE,
  model_id     text NOT NULL,
  state        text NOT NULL,
  size_bytes   bigint NOT NULL DEFAULT 0,
  done_bytes   bigint NOT NULL DEFAULT 0,
  speed        bigint NOT NULL DEFAULT 0,
  message      text NOT NULL DEFAULT '',
  last_used_at timestamptz,
  verified_at  timestamptz,
  PRIMARY KEY (node, model_id)
);
-- 希望某个节点持有某个模型：固定、热备或手动预热。运行中的副本不需要写在这里。
CREATE TABLE cache_wants (
  node        text NOT NULL REFERENCES nodes(name) ON DELETE CASCADE,
  model_id    text NOT NULL REFERENCES models(id) ON DELETE CASCADE,
  reason      text NOT NULL CHECK (reason IN ('pin','standby','warm')),
  deployment  text NOT NULL DEFAULT '',
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (node, model_id, reason, deployment)
);

CREATE TABLE engines (
  name        text PRIMARY KEY,
  title       text NOT NULL,
  description text NOT NULL DEFAULT ''
);
CREATE TABLE engine_versions (
  engine      text NOT NULL REFERENCES engines(name) ON DELETE CASCADE,
  name        text NOT NULL,
  version     bigint NOT NULL DEFAULT 1,
  builtin     boolean NOT NULL DEFAULT false,
  yaml        text NOT NULL,
  spec        jsonb NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (engine, name)
);

CREATE SEQUENCE deployment_color;
COMMENT ON SEQUENCE deployment_color IS '部署颜色按创建顺序分配，永不重排';
CREATE TABLE deployments (
  name           text PRIMARY KEY,
  version        bigint NOT NULL DEFAULT 1,
  replicas       int NOT NULL,
  revision       int NOT NULL,
  color          int NOT NULL DEFAULT nextval('deployment_color'),
  allow_downtime boolean NOT NULL DEFAULT false,
  deleting       boolean NOT NULL DEFAULT false,
  kind           text NOT NULL DEFAULT '',
  cold_start     double precision NOT NULL DEFAULT 0,
  near_limit     text NOT NULL DEFAULT '',
  created_at     timestamptz NOT NULL DEFAULT now(),
  updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE revisions (
  deployment  text NOT NULL REFERENCES deployments(name) ON DELETE CASCADE,
  number      int  NOT NULL,
  spec        jsonb NOT NULL,
  input_spec  jsonb NOT NULL,
  engine_spec jsonb NOT NULL,
  engine_yaml text NOT NULL,
  image       text NOT NULL,
  model_id    text NOT NULL DEFAULT '',
  created_by  text NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (deployment, number)
);
COMMENT ON COLUMN revisions.input_spec IS '用户提交的原文；spec 是固定版本之后的结果';
CREATE TABLE replicas (
  id             text PRIMARY KEY,
  deployment     text NOT NULL REFERENCES deployments(name) ON DELETE CASCADE,
  idx            int NOT NULL,
  revision       int NOT NULL,
  state          text NOT NULL,
  reason         text NOT NULL DEFAULT '',
  diagnosis      jsonb,
  generation     int NOT NULL DEFAULT 1,
  replaces       text NOT NULL DEFAULT '',
  avoid_devices  text[] NOT NULL DEFAULT '{}',
  place_reasons  text[] NOT NULL DEFAULT '{}',
  created_at     timestamptz NOT NULL DEFAULT now(),
  ready_at       timestamptz,
  drain_deadline timestamptz,
  drain_started  timestamptz
);
CREATE INDEX replicas_deployment ON replicas (deployment);
-- 一个副本由一个或多个成员组成（ADR 0005）。
CREATE TABLE members (
  replica_id   text NOT NULL REFERENCES replicas(id) ON DELETE CASCADE,
  rank         int  NOT NULL,
  node         text NOT NULL,
  devices      text[] NOT NULL,
  phase        text NOT NULL DEFAULT '',
  progress     double precision NOT NULL DEFAULT 0,
  message      text NOT NULL DEFAULT '',
  attempt      int NOT NULL DEFAULT 0,
  port         int NOT NULL DEFAULT 0,
  dist_port    int NOT NULL DEFAULT 0,
  address      text NOT NULL DEFAULT '',
  engine_key   bytea,
  container_id text NOT NULL DEFAULT '',
  command      text NOT NULL DEFAULT '',
  node_state   text NOT NULL DEFAULT '',
  diagnosis    jsonb,
  generation   int NOT NULL DEFAULT 0,
  PRIMARY KEY (replica_id, rank)
);
CREATE INDEX members_node ON members (node);

-- 连接过的网关。节点防火墙按这里的地址放行，控制面重启后、网关重连前也不能漏掉。
CREATE TABLE gateways (
  id         text PRIMARY KEY,
  addresses  text[] NOT NULL DEFAULT '{}',
  version    text NOT NULL DEFAULT '',
  last_seen  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE services (
  name        text PRIMARY KEY,
  version     bigint NOT NULL DEFAULT 1,
  spec        jsonb NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE api_keys (
  id           text PRIMARY KEY,
  name         text NOT NULL,
  version      bigint NOT NULL DEFAULT 1,
  hash         text NOT NULL UNIQUE,
  prefix       text NOT NULL,
  services     text[] NOT NULL DEFAULT '{}',
  owner        text NOT NULL DEFAULT '',
  expires_at   timestamptz,
  max_inflight int NOT NULL DEFAULT 0,
  revoked      boolean NOT NULL DEFAULT false,
  created_at   timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz
);
CREATE TABLE secrets (
  name        text PRIMARY KEY,
  type        text NOT NULL,
  version     bigint NOT NULL DEFAULT 1,
  registry    text NOT NULL DEFAULT '',
  username    text NOT NULL DEFAULT '',
  value       bytea NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE events (
  id       bigserial PRIMARY KEY,
  time     timestamptz NOT NULL DEFAULT now(),
  level    text NOT NULL,
  object   text NOT NULL,
  reason   text NOT NULL,
  message  text NOT NULL,
  actor    text NOT NULL DEFAULT ''
);
CREATE INDEX events_object_time ON events (object, time DESC);
CREATE INDEX events_time ON events (time DESC);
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

CREATE TABLE audit_logs (
  id        bigserial PRIMARY KEY,
  time      timestamptz NOT NULL DEFAULT now(),
  actor     text NOT NULL,
  source    text NOT NULL,
  action    text NOT NULL,
  object    text NOT NULL,
  revision  int,
  status    int NOT NULL,
  detail    text NOT NULL DEFAULT ''
);
CREATE INDEX audit_time ON audit_logs (time DESC);
-- 只追加：禁止修改；只有带保留期标记的清理事务可以删除。
-- +goose StatementBegin
CREATE FUNCTION audit_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' AND current_setting('yaihub.audit_retention', true) = 'on' THEN
    RETURN OLD;
  END IF;
  RAISE EXCEPTION '审计日志只能追加';
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_append_only BEFORE UPDATE OR DELETE ON audit_logs FOR EACH ROW EXECUTE FUNCTION audit_append_only();

CREATE TABLE usage_batches (
  id    text PRIMARY KEY,
  time  timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE usage_batches IS '网关上传批次的去重记录，保留 1 天';
CREATE TABLE usage_minutes (
  minute        timestamptz NOT NULL,
  key_id        text NOT NULL,
  service       text NOT NULL,
  requests      bigint NOT NULL DEFAULT 0,
  input_tokens  bigint NOT NULL DEFAULT 0,
  output_tokens bigint NOT NULL DEFAULT 0,
  errors        bigint NOT NULL DEFAULT 0,
  ttft_hist     bigint[] NOT NULL,
  latency_hist  bigint[] NOT NULL,
  PRIMARY KEY (minute, key_id, service)
);
-- 逐请求的流量形状：只有长度和时间，没有内容。按天分区，分区由控制面创建和删除。
CREATE TABLE traffic_shapes (
  time          timestamptz NOT NULL,
  service       text NOT NULL,
  deployment    text NOT NULL,
  input_tokens  int NOT NULL,
  output_tokens int NOT NULL,
  stream        boolean NOT NULL
) PARTITION BY RANGE (time);
CREATE TABLE metric_minutes (
  minute  timestamptz NOT NULL,
  object  text NOT NULL,
  metric  text NOT NULL,
  value   double precision NOT NULL,
  PRIMARY KEY (minute, object, metric)
);

-- +goose Down
DROP TABLE gateways, metric_minutes, traffic_shapes, usage_minutes, usage_batches, audit_logs, webhook_deliveries, events, secrets, api_keys, services,
  members, replicas, revisions, deployments, engine_versions, engines, cache_wants, cache_entries, models, devices, nodes, node_tokens, sessions, users, cluster;
DROP SEQUENCE deployment_color;
DROP FUNCTION audit_append_only;
