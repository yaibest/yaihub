#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# PostgreSQL 主备的容器入口。用法：postgres.sh primary | standby
# 主库第一次启动时建好复制用户；备库第一次启动时从主库拷一份数据，之后持续追主库。
# 主库坏了：在备库上运行 pg_ctl promote（见 docs/guide/ha.md），再用 standby 角色重建坏掉的那台。
set -euo pipefail
: "${REPLICATION_PASSWORD:?}"
case "${1:-}" in
primary)
  cat > /docker-entrypoint-initdb.d/10-replication.sh <<'S'
psql -v ON_ERROR_STOP=1 -v pw="$REPLICATION_PASSWORD" --username "$POSTGRES_USER" <<'Q'
CREATE ROLE replicator REPLICATION LOGIN PASSWORD :'pw';
Q
echo "host replication replicator all scram-sha-256" >> "$PGDATA/pg_hba.conf"
S
  ;;
standby)
  : "${PRIMARY_HOST:?}"
  if [ ! -s "$PGDATA/PG_VERSION" ]; then
    mkdir -p "$PGDATA"; chown -R postgres:postgres "$(dirname "$PGDATA")"; chmod 700 "$PGDATA"
    echo "从 $PRIMARY_HOST:${PRIMARY_PORT:-5432} 拷贝数据…"
    until PGPASSWORD=$REPLICATION_PASSWORD gosu postgres pg_basebackup -h "$PRIMARY_HOST" -p "${PRIMARY_PORT:-5432}" -U replicator -D "$PGDATA" -R -X stream -c fast; do
      find "$PGDATA" -mindepth 1 -delete; sleep 2
    done
  fi
  ;;
*) sed -n '3,5s/^# //p' "$0"; exit 2 ;;
esac
exec docker-entrypoint.sh postgres -c max_wal_senders=5 -c wal_keep_size=1GB -c hot_standby=on -c tcp_keepalives_idle=5 -c tcp_keepalives_interval=3 -c tcp_keepalives_count=3
