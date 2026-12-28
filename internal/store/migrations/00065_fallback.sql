-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 正在用备用目标的服务（2-L6）。备用目标本身写在服务的 spec 里，这里只记状态，用来写开始和结束的事件。
CREATE TABLE service_fallbacks (
    service text PRIMARY KEY REFERENCES services (name) ON DELETE CASCADE ON UPDATE CASCADE,
    target  text        NOT NULL,
    busy    boolean     NOT NULL,
    since   timestamptz NOT NULL DEFAULT now()
);
COMMENT ON COLUMN service_fallbacks.busy IS '分流的目标是好的，只是接不下了';

-- +goose Down
DROP TABLE service_fallbacks;
