-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- 个人密钥（2-L2）。已有的密钥都算应用密钥。
ALTER TABLE api_keys ADD COLUMN person text NOT NULL DEFAULT '';
CREATE INDEX api_keys_person ON api_keys (person) WHERE person<>'';
COMMENT ON COLUMN api_keys.person IS '个人密钥是谁的；空表示应用密钥。人删掉以后，密钥要留着给用量对名字，所以没有外键';

ALTER TABLE projects ADD COLUMN self_service boolean NOT NULL DEFAULT true;
COMMENT ON COLUMN projects.self_service IS '成员能不能自己建个人密钥';

ALTER TABLE users ADD COLUMN lost_reason text NOT NULL DEFAULT '';
COMMENT ON COLUMN users.lost_reason IS '和 LDAP 核对时，这个人为什么不能再用了；登录成功或下次核对正常就清掉';

ALTER TABLE cluster ADD COLUMN directory_check jsonb NOT NULL DEFAULT '{}';
COMMENT ON COLUMN cluster.directory_check IS '最近一次和 LDAP 核对账号的结果';

-- +goose Down
UPDATE api_keys SET revoked=true WHERE person<>'';
ALTER TABLE cluster DROP COLUMN directory_check;
ALTER TABLE users DROP COLUMN lost_reason;
ALTER TABLE projects DROP COLUMN self_service;
ALTER TABLE api_keys DROP COLUMN person;
