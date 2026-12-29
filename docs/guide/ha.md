# 控制面高可用

默认的单台控制节点坏了，**推理不受影响**：网关如果在别的机器上，会按本地快照继续转发；引擎照常运行。受影响的是管理操作、故障迁移，以及跟着这台机器一起停掉的网关。需要避免这些时，再按本文部署。

## 组成

| 组件 | 数量 | 坏一台时 |
|---|---|---|
| 控制面 | 2 台以上，一主多备 | 备实例自动接管，30 秒内完成；期间推理照常 |
| 网关 | 2 台以上，都在服务 | 负载均衡摘除坏的那台；正在它上面的请求会中断 |
| PostgreSQL | 主库加备库 | 见 [数据库切换](#数据库切换)；期间推理照常 |
| 负载均衡 | 你已有的，或 HAProxy 加 keepalived | — |

备实例也能打开控制台、调用接口：它把请求转给主实例。

## 部署

下面用两台控制节点 A（10.0.0.1）、B（10.0.0.2），负载均衡地址是 `yaihub.example.com`。文件在 `deploy/ha/`。

1. **数据库。** 已有高可用的 PostgreSQL（云数据库、Patroni、CloudNativePG）就直接用，跳过这一步。连接不能经过 PgBouncer 的事务池模式，否则选主的锁会失效。没有的话，两台都放上 `postgres.yaml`、`postgres.sh`，在 `.env` 里写好密码，A 设 `PG_ROLE=primary`，B 设 `PG_ROLE=standby` 和 `PG_PRIMARY_HOST=10.0.0.1`，先 A 后 B 执行：

   ```bash
   docker compose -f postgres.yaml up -d --wait
   ```

2. **第一台控制面。** 在 A 上按 [安装](install.md) 做，但改两处：`YAIHUB_DATABASE` 写上两台数据库，只连能写的那台；`YAIHUB_ADVERTISE_URL` 写本机地址。

   ```
   YAIHUB_DATABASE=postgres://yaihub:<密码>@10.0.0.1:25432,10.0.0.2:25432/yaihub?target_session_attrs=read-write
   YAIHUB_PUBLIC_URL=https://yaihub.example.com:8443
   YAIHUB_ADVERTISE_URL=https://10.0.0.1:8080
   ```

3. **复制数据目录。** 把 A 的 `data/server` 整个目录复制到 B 的同一位置，**保留权限**。里面是 CA 和主密钥，所有实例必须相同；它们生成后不再变化，复制一次即可。
   上传过音色时例外：音色也在这个目录里，会不断变化。两台都要改用同一个对象存储，写进 `.env`；不用音色功能就不用设：

   ```
   YAIHUB_VOICE_STORE=s3://<桶>/<前缀>?endpoint=https://<主机>&region=<区域>
   YAIHUB_S3_ACCESS_KEY=<访问密钥>
   YAIHUB_S3_SECRET_KEY=<私有密钥>
   ```

   音频先加密再上传。改设置不会搬走已有的音色，要自己把 `data/server` 里的音色文件传上去，或重新上传音色。

   [定时备份](install.md#备份与恢复) 也要存到对象存储：只有主实例备份，存在本机目录里的话，换主以后就分散在两台上。
4. **第二台控制面。** 在 B 上用同样的配置启动，`YAIHUB_ADVERTISE_URL` 改成 `https://10.0.0.2:8080`。
5. **网关。** 两台各起一个。`YAIHUB_SERVER` 写两个地址，逗号分隔。
6. **负载均衡。** 参考 `haproxy.cfg`。

已有的单机部署改成高可用，也是从第 1 步开始：先用 [备份和恢复](install.md#备份与恢复) 把数据库搬过去。节点不用重新加入，它们会从控制面收到新的地址。

## 去掉一台网关

用 `docker compose stop gateway` 正常停掉的，什么都不用做。

机器坏了、不会再回来的，要在“系统设置 → 平台 → 网关”里移除，或运行 `yaihub gateway rm <编号>`。不移除的话，平台一直以为它还在接请求，替它留着一份限流和额度，其他网关用不满。断开超过 1 分钟时，总览里会提醒。

## 确认正常

```bash
curl -k https://10.0.0.1:8080/healthz/leader   # 主实例返回 200，备实例返回 503
curl -k https://10.0.0.2:8080/healthz/leader
```

## 切换演练

上线前做一遍，之后每季度一次。演练时对一个服务持续发请求，全程应该没有失败。

1. 找到主实例所在的机器，`docker compose stop server`。
2. 另一台在 30 秒内变成主实例；控制台能打开，节点都在线。
3. 把停掉的那台启动，它变成备用。

### 数据库切换

自带的主备方案**不会自动切换**，要人来确认，避免网络抖动时出现两个主库。要自动切换请用 Patroni 这类方案。

1. 确认主库真的停了：`docker compose -f postgres.yaml stop`。**主库没停就提升备库，会出现两个都能写的库。**
2. 在备库上提升：

   ```bash
   docker compose -f postgres.yaml exec -u postgres postgres pg_ctl promote
   ```

3. 控制面自动连上新的主库，不用改配置。
4. 坏掉的那台修好后，清空它的 `data/postgres`，改成 `PG_ROLE=standby`、`PG_PRIMARY_HOST` 指向新主库，再启动。

复制是异步的：主库突然断电时，最后不到一秒的管理操作可能丢失。正在运行的副本不受影响。

## 恢复演练

打开 [定时备份](install.md#备份与恢复) 之后做一遍，之后每季度一次。找一台**不是控制节点**的机器，恢复出另外一套，看完就删，不影响正在用的那一套。

1. 从对象存储取一份最新的备份，和私钥 `backup.key` 一起放到这台机器的安装目录里。
2. 装一套空的，再把备份恢复进去：

   ```bash
   ./install.sh --address <这台机器的地址>
   docker compose stop server gateway
   docker compose run --rm -T --no-deps --cap-add DAC_READ_SEARCH -v "$PWD/backup.key:/backup.key:ro" \
     server restore --force --drill --key /backup.key - < yaihub-….tar.gz.age
   docker compose up -d --wait server
   ```

   `--drill` 会关掉这一套的推送、日志外送和定时备份，不会惊动值班的人，也不会动真的备份。
3. 用原来的账号和密码登录这台机器的控制台，核对部署、服务、密钥、凭据、用户都在。节点会显示失联，这是对的：它们连的还是真的那一套。
4. 记下用了多久，然后删掉：`docker compose down -v`，再删掉安装目录和私钥。

真的要恢复时，步骤一样，在原来的机器上做，不加 `--drill`。有多个控制面时，先把它们都停掉，在一台上恢复，再把 `data/server` 复制到其他几台，最后一起启动。

## 升级

先升级备实例，再升级主实例。两个版本会短暂同时存在，允许相差的版本见 [版本兼容](../dev/compatibility.md)。
