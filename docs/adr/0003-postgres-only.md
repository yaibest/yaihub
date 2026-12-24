---
status: proposed
---

# 只支持 PostgreSQL

控制面只用 PostgreSQL，不提供 SQLite 选项。控制面多副本高可用依赖数据库选主（advisory lock）和变更通知（LISTEN/NOTIFY），SQLite 做不到；同时支持两种数据库，等于每个功能都要测两遍。快速上手用的 docker compose 自带一个 PostgreSQL 容器，体验上和单文件数据库差别不大。

## Consequences

- 有的企业要求用 MySQL 或国产数据库（GPUStack 已支持 openGauss 和 OceanBase）。以后有真实需求时再评估；在此之前数据访问只写标准 SQL，选主和变更通知集中在一个模块里，降低以后迁移的成本。
