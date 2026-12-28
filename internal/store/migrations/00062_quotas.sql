-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 额度（2-L3）。
ALTER TABLE projects ADD COLUMN quota jsonb NOT NULL DEFAULT '{}';
ALTER TABLE projects ADD COLUMN person_quota jsonb NOT NULL DEFAULT '{}';
ALTER TABLE member_settings ADD COLUMN quota jsonb;
ALTER TABLE api_keys ADD COLUMN quota jsonb NOT NULL DEFAULT '{}';
COMMENT ON COLUMN projects.quota IS '一天或一个月一共能用多少';
COMMENT ON COLUMN projects.person_quota IS '每个人的默认额度';
COMMENT ON COLUMN member_settings.quota IS '单独给这个人定的额度；空表示用项目里的默认值';

-- 用量表写下当时的项目、归属人和目标，以后密钥换了项目，历史不跟着变。
ALTER TABLE usage_minutes ADD COLUMN project text NOT NULL DEFAULT '', ADD COLUMN person text NOT NULL DEFAULT '', ADD COLUMN target text NOT NULL DEFAULT '';
COMMENT ON COLUMN usage_minutes.person IS '个人密钥的主人，或体验页的使用人';
COMMENT ON COLUMN usage_minutes.target IS '处理请求的部署；升级前的记录没有';
UPDATE usage_minutes m SET project=coalesce((SELECT project FROM api_keys WHERE id=m.key_id), (SELECT project FROM services WHERE name=m.service), ''),
  person=CASE WHEN m.key_id LIKE 'playground/%' THEN substr(m.key_id, 12) ELSE coalesce((SELECT person FROM api_keys WHERE id=m.key_id), '') END;
ALTER TABLE usage_minutes DROP CONSTRAINT usage_minutes_pkey, ADD PRIMARY KEY (minute, key_id, service, project, target);

CREATE TABLE quota_usage (
  period   text NOT NULL CHECK (period IN ('day', 'month')),
  start    date NOT NULL,
  subject  text NOT NULL,
  tokens   bigint NOT NULL DEFAULT 0,
  requests bigint NOT NULL DEFAULT 0,
  images   bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (start, period, subject)
);
COMMENT ON TABLE quota_usage IS '额度的已用量，和 usage_minutes 在同一个事务里写。没设额度的也记，以后设了马上就有数';
COMMENT ON COLUMN quota_usage.subject IS 'project/<名字>、person/<项目>/<名字>、key/<标识>';
-- 升级前的用量也算上，时区用默认的。
WITH u AS (
  SELECT (minute AT TIME ZONE 'Asia/Shanghai')::date AS day, input_tokens+output_tokens AS tokens, requests-errors AS requests, images,
    array_remove(ARRAY[CASE WHEN project<>'' THEN 'project/'||project END, CASE WHEN project<>'' AND person<>'' THEN 'person/'||project||'/'||person END,
      CASE WHEN key_id<>'' AND key_id NOT LIKE 'playground/%' THEN 'key/'||key_id END], NULL) AS subjects
  FROM usage_minutes WHERE minute>now()-interval '33 days')
INSERT INTO quota_usage (period, start, subject, tokens, requests, images)
  SELECT p, date_trunc(p, day)::date, s, sum(tokens), sum(requests), sum(images) FROM u, unnest(subjects) s, unnest(ARRAY['day', 'month']) p GROUP BY 1, 2, 3;

CREATE TABLE quota_alerts (
  subject text NOT NULL,
  mark    text NOT NULL,
  time    timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (subject, mark)
);
COMMENT ON TABLE quota_alerts IS '额度快用完的事件发过没有。mark 是周期、种类和当时的上限，改了额度会重新发';

ALTER TABLE gateways ADD COLUMN farewell boolean NOT NULL DEFAULT false, ADD COLUMN away_since timestamptz, ADD COLUMN shares jsonb;
COMMENT ON COLUMN gateways.farewell IS '退出前会告别。这样的网关不告而别时，限流和额度一直替它留着一份，直到它回来或被移除';
COMMENT ON COLUMN gateways.shares IS '断开时分给它的额度：对象 → 日子和数量';

-- +goose Down
ALTER TABLE gateways DROP COLUMN farewell, DROP COLUMN away_since, DROP COLUMN shares;
DROP TABLE quota_alerts, quota_usage;
CREATE TEMP TABLE merged ON COMMIT DROP AS
  SELECT minute, key_id, service, sum(requests)::bigint AS requests, sum(input_tokens)::bigint AS input_tokens, sum(output_tokens)::bigint AS output_tokens, sum(errors)::bigint AS errors, sum(images)::bigint AS images,
    (SELECT array_agg(n ORDER BY i) FROM (SELECT i, sum(x)::bigint AS n FROM usage_minutes o, unnest(o.ttft_hist) WITH ORDINALITY AS h(x, i) WHERE (o.minute, o.key_id, o.service)=(m.minute, m.key_id, m.service) GROUP BY i) t) AS ttft_hist,
    (SELECT array_agg(n ORDER BY i) FROM (SELECT i, sum(x)::bigint AS n FROM usage_minutes o, unnest(o.latency_hist) WITH ORDINALITY AS h(x, i) WHERE (o.minute, o.key_id, o.service)=(m.minute, m.key_id, m.service) GROUP BY i) t) AS latency_hist
  FROM usage_minutes m GROUP BY minute, key_id, service HAVING count(*)>1;
DELETE FROM usage_minutes u USING merged m WHERE (u.minute, u.key_id, u.service)=(m.minute, m.key_id, m.service);
ALTER TABLE usage_minutes DROP CONSTRAINT usage_minutes_pkey, DROP COLUMN project, DROP COLUMN person, DROP COLUMN target;
ALTER TABLE usage_minutes ADD PRIMARY KEY (minute, key_id, service);
INSERT INTO usage_minutes (minute, key_id, service, requests, input_tokens, output_tokens, errors, images, ttft_hist, latency_hist)
  SELECT minute, key_id, service, requests, input_tokens, output_tokens, errors, images, ttft_hist, latency_hist FROM merged;
ALTER TABLE api_keys DROP COLUMN quota;
ALTER TABLE member_settings DROP COLUMN quota;
ALTER TABLE projects DROP COLUMN person_quota;
ALTER TABLE projects DROP COLUMN quota;
