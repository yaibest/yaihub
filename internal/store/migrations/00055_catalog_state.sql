-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 不发版就更新的目录，见 docs/design/03-engines.md#更新目录。引擎版本另外写进 engine_versions。
CREATE TABLE catalog_state (
    one        boolean PRIMARY KEY DEFAULT true CHECK (one),
    released   timestamptz,
    files      jsonb NOT NULL DEFAULT '{}',
    applied_at timestamptz,
    checked_at timestamptz,
    changes    text[] NOT NULL DEFAULT '{}',
    problem    text NOT NULL DEFAULT ''
);
COMMENT ON TABLE catalog_state IS '更新来的目录，和最近一次检查远程目录的结果';
COMMENT ON COLUMN catalog_state.released IS '更新来的目录的发布时间；没有，或早于安装包自带的，就用自带的';
COMMENT ON COLUMN catalog_state.files IS '更新来的目录的内容：路径到原文';
COMMENT ON COLUMN catalog_state.changes IS '远程目录里还没有生效的改动';

-- +goose Down
DROP TABLE catalog_state;
