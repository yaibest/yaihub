-- SPDX-License-Identifier: Apache-2.0
-- 节点代理的分批升级。
-- +goose Up
CREATE TABLE node_upgrades (
  id         text PRIMARY KEY,
  image      text NOT NULL,
  state      text NOT NULL,
  nodes      jsonb NOT NULL,
  created_by text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE node_upgrades;
