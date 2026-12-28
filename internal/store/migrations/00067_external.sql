-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 外部来源（2-L7）。凭据只存名字；放行了哪些项目、月上限和单价都在 spec 里。
CREATE TABLE external_providers (
    name       text PRIMARY KEY,
    version    bigint      NOT NULL DEFAULT 1,
    spec       jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE external_providers;
