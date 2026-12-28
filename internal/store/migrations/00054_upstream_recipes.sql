-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 引擎官方配方：只当作新建部署时的建议，丢了可以重新取，见 docs/design/15-easy-deploy.md#从哪里取。
CREATE TABLE upstream_recipes (
    id    text PRIMARY KEY,
    repos text[] NOT NULL,
    etag  text NOT NULL DEFAULT '',
    data  json NOT NULL
);
CREATE INDEX upstream_recipes_repos ON upstream_recipes USING gin (repos);
COMMENT ON TABLE upstream_recipes IS '引擎官方配方';
COMMENT ON COLUMN upstream_recipes.repos IS '管哪些仓库，小写';
COMMENT ON COLUMN upstream_recipes.data IS '精简后的配方；不用 jsonb，因为功能的先后顺序有意义';
CREATE TABLE upstream_state (
    one        boolean PRIMARY KEY DEFAULT true CHECK (one),
    source     text NOT NULL,
    hardware   jsonb NOT NULL DEFAULT '{}',
    updated_at timestamptz,
    checked_at timestamptz,
    changed    int NOT NULL DEFAULT 0,
    problem    text NOT NULL DEFAULT ''
);
COMMENT ON TABLE upstream_state IS '官方配方最近一次更新的情况';
COMMENT ON COLUMN upstream_state.updated_at IS '表里的内容是什么时候的；早于安装包里的快照时用快照';

-- +goose Down
DROP TABLE upstream_state;
DROP TABLE upstream_recipes;
