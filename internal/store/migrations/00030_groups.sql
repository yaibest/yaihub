-- SPDX-License-Identifier: Apache-2.0
-- 跨节点副本、优先级与预留、温备副本。
-- +goose Up
ALTER TABLE deployments ADD COLUMN priority int NOT NULL DEFAULT 0;
ALTER TABLE deployments ADD COLUMN warm_standby int NOT NULL DEFAULT 0;
ALTER TABLE replicas ADD COLUMN standby boolean NOT NULL DEFAULT false;
ALTER TABLE replicas ADD COLUMN dist_port int NOT NULL DEFAULT 0;
ALTER TABLE replicas ADD COLUMN restarts  int NOT NULL DEFAULT 0;
ALTER TABLE members  ADD COLUMN no_retry  boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE members  DROP COLUMN no_retry;
ALTER TABLE replicas DROP COLUMN restarts;
ALTER TABLE replicas DROP COLUMN dist_port;
ALTER TABLE replicas DROP COLUMN standby;
ALTER TABLE deployments DROP COLUMN warm_standby;
ALTER TABLE deployments DROP COLUMN priority;
