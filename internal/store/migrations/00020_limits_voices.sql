-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
ALTER TABLE api_keys ADD COLUMN rpm bigint NOT NULL DEFAULT 0, ADD COLUMN tpm bigint NOT NULL DEFAULT 0, ADD COLUMN max_sessions int NOT NULL DEFAULT 0;

CREATE TABLE voices (
  id           text PRIMARY KEY,
  name         text NOT NULL,
  project      text NOT NULL REFERENCES projects(name),
  consent      text NOT NULL,
  ref_text     bytea NOT NULL,
  description  text NOT NULL DEFAULT '',
  services     text[] NOT NULL DEFAULT '{}',
  content_type text NOT NULL,
  size_bytes   bigint NOT NULL,
  uploaded_by  text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX voices_name ON voices (lower(name));
COMMENT ON COLUMN voices.id IS '重新上传后改变；加密后的音频以它为名放在文件或对象存储里';
COMMENT ON COLUMN voices.ref_text IS '参考音频的文字内容，属于个人信息，加密保存';
-- 等待清掉的音频。先删记录再删文件，中途退出也不会漏。
CREATE TABLE voice_trash (
  id    text PRIMARY KEY,
  time  timestamptz NOT NULL DEFAULT now()
);
-- 谁用过哪个音色。音色删除后仍保留，用于追溯。
CREATE TABLE voice_usage (
  voice_id     text NOT NULL,
  voice_name   text NOT NULL,
  key_id       text NOT NULL,
  requests     bigint NOT NULL DEFAULT 0,
  last_used_at timestamptz NOT NULL,
  PRIMARY KEY (voice_id, key_id)
);

-- +goose Down
DROP TABLE voice_usage, voice_trash, voices;
ALTER TABLE api_keys DROP COLUMN rpm, DROP COLUMN tpm, DROP COLUMN max_sessions;
