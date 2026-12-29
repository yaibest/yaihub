# 安装与运维

## 要求

| | 控制节点 | GPU 节点 |
|---|---|---|
| 系统 | Linux，amd64 或 arm64 | Linux，amd64 或 arm64 |
| Docker | 25 以上，带 compose 插件 | 25 以上 |
| 加速卡 | 不需要 | NVIDIA，已装驱动和 NVIDIA Container Toolkit；NVSwitch 机器还要 Fabric Manager |
| 硬件 | 4 核、8 GB 内存、50 GB 磁盘起步 | 按模型大小；节点代理最多用 4 核、4 GB |
| 时间 | 已同步 | 与控制节点相差不到 2 秒 |

单机试用时，两者可以是同一台。

**节点代理要用 Docker socket，这等同于节点的 root 权限。** 只在交给 yaihub 管理的机器上安装。

### 磁盘

见 [节点上的磁盘规划建议](../design/13-node-agent.md#节点上的磁盘规划建议)。最重要的一条：给 `/var/lib/yaihub/models` 单独一块 NVMe。

控制节点的数据库主要是用量在长，都会自动清理：

| 内容 | 每天 | 留多久 | 最多 |
|---|---|---|---|
| 用量：每把密钥、每个服务，每一分钟都有请求时 | 2 MB | 400 天 | 0.8 GB |
| 最终用户：打开了统计的每把密钥，一天有 1 万个人在用时 | 3 MB | 90 天 | 0.3 GB |

2026-12-28 实测。一天里每人发 1 次和发 20 次，占的一样多。每把密钥一天最多记 1 万个最终用户，再多也不会涨。

### 防火墙

| 从 | 到 | 端口 |
|---|---|---|
| 浏览器、命令行、GPU 节点 | 控制节点 | 8080 |
| 调用方 | 控制节点（网关） | 8000 |
| 网关 | GPU 节点 | 20000–24999 |
| GPU 节点之间（跨节点副本） | GPU 节点 | 25000–29999 |
| Prometheus（可选） | GPU 节点 | 19091 |
| Prometheus（可选） | 控制节点 | 19092（网关）、19093（控制面） |

副本端口由节点代理在主机防火墙上限制为只允许网关访问，不需要手工配置。节点上有别的程序在用这两段端口时，接入前检查会给出一段能用的，在加入命令末尾加上 `--replica-ports` 和 `--dist-ports` 即可。

节点上可以有别的程序同时用卡：平台会扣掉它们占的显存。它们占得多的卡，部署时要填显存预算才能用。

## 安装控制节点

在控制节点上下载并解开安装文件（命令见 [快速开始](quickstart.md#1-安装控制面)，也就是仓库里的 `deploy/compose` 目录），运行：

```bash
./install.sh --address <其他机器能访问到的本机地址>
```

| 选项 | 作用 |
|---|---|
| `--dir` | 数据目录，默认是当前目录下的 `data` |
| `--port`、`--gateway-port` | 换端口 |
| `--cert`、`--key` | 使用企业自己的证书。网关同时改为 HTTPS |
| `--registry` | 从 ghcr.io 的镜像站拉平台自己的镜像，例如 `ghcr.nju.edu.cn`；加入节点的命令也会用它 |
| `--offline` | 先导入离线安装包里的镜像 |

重复运行是安全的，已有的配置和数据都保留。

**国内直连 ghcr.io 可能很慢，建议加上 `--registry ghcr.nju.edu.cn`。** 实测同一台机器：直连装完用了 7 分半，节点镜像走镜像站 20 秒拉完。

**网关默认是 HTTP。** 平台自己签发的证书不被 OpenAI SDK 信任，要用 HTTPS 就提供企业证书。更换证书时，覆盖 `<数据目录>/tls` 里的文件即可，网关不用重启。

## 核对下载的东西

每个版本都签了名，能确认镜像和文件是这个仓库的发布流程做出来的，中途没有被换过。需要 [cosign](https://github.com/sigstore/cosign/releases) 3，2 不认这种签名；不用注册账号；这台机器要能上外网。`v0.1.0-rc.1` 还没有签名。

```bash
V=<版本>     # 例如 0.1.0
WHO=https://github.com/yaibest/yaihub/.github/workflows/release.yml@refs/tags/v$V
FROM=https://token.actions.githubusercontent.com

# 镜像
cosign verify --certificate-identity $WHO --certificate-oidc-issuer $FROM ghcr.io/yaibest/yaihub-server:$V
cosign verify --certificate-identity $WHO --certificate-oidc-issuer $FROM ghcr.io/yaibest/yaihub-node:$V

# 离线安装包、命令行程序、compose 文件：先核对 SHA256SUMS 的签名，再核对文件。都在 Release 的附件里
cosign verify-blob --certificate-identity $WHO --certificate-oidc-issuer $FROM --bundle SHA256SUMS.sigstore.json SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
```

**从镜像站拉的，用摘要核对。** 镜像站没有签名，但内容一样，摘要就一样：

```bash
D=$(docker image inspect -f '{{index .RepoDigests 0}}' ghcr.nju.edu.cn/yaibest/yaihub-server:$V)
cosign verify --certificate-identity $WHO --certificate-oidc-issuer $FROM ghcr.io/yaibest/yaihub-server@${D##*@}
```

**物料清单**也在附件里，文件名以 `.cdx.json` 结尾，是 CycloneDX 格式。能导入 Dependency-Track 一类的工具，查平台用了哪些开源软件、有没有漏洞。

## 加入 GPU 节点

控制台“节点” → “添加节点”，把命令复制到新机器上执行。令牌一小时内有效，只能用一次。

正式使用前建议运行一次节点验收：`yaihub node accept <名称>`。验收要用多卡通信测试镜像，准备方法见节点代理的 `--comm-test-image` 选项；没有时跳过这一项。

## 部署策略

每台节点可以放一份策略文件，**控制面不能覆盖**，用来限制能运行什么。文件是节点上的 `/var/lib/yaihub/policy.yaml`：

```yaml
kind: NodePolicy
allowedRegistries: [docker.io/vllm, docker.io/lmsysorg]   # 允许的镜像仓库；不写表示不限
allowedHostPaths: [/data/models]                          # 允许挂载的主机目录
allowRemoteCode: false                                    # 是否允许执行模型仓库里的代码
```

修改后对新启动的副本生效。特权模式始终禁止。

## 内部镜像仓库

在“设置”里填镜像地址改写规则和仓库凭据。仓库用私有证书时，还要让每台节点的 Docker 信任它，不用重启 Docker：

```bash
mkdir -p /etc/docker/certs.d/<仓库地址:端口>
cp ca.crt /etc/docker/certs.d/<仓库地址:端口>/ca.crt
```

配好后在节点详情页运行“连通性检查”，会显示能否访问、凭据是否有效。

## 备份与恢复

**每天自动备份**，在“系统设置 → 备份”里打开，三步：

1. 在自己的电脑上生成一对密钥。没有装 `yaihub` 命令时，用镜像也行：

   ```bash
   yaihub backup key -o backup.key
   docker run --rm ghcr.io/yaibest/yaihub-server:<版本> backup key > backup.key
   ```

2. 把屏幕上的公钥填进设置。`backup.key` 是私钥，存到控制节点以外的地方，最好存两份。**丢了它，备份就谁也解不开了。**
3. 选存到哪里。推荐对象存储；存在控制节点的目录里时，机器坏了备份也就没了。保存后会马上备份一次，在同一页能看到结果。

备份失败会发事件、每 10 分钟再试，成功了再发一条。备份是标准的 [age](https://age-encryption.org) 格式，不用 yaihub 也能解开：`age -d -i backup.key 备份文件 | tar tz`。担心以后的量子计算机时，用 `age-keygen -pq` 生成密钥，公钥照样填进去。

**手动备份一次**，加 `--public-key <公钥>` 就是加密的：

```bash
docker compose exec -T server /yaihub backup -o - > yaihub-$(date +%F).tar.gz
```

备份里有数据库、CA 和加密凭据用的主密钥，没有加密的**要当作机密保管**。模型缓存、请求记录和最终用户的统计不在里面。

**恢复：**

```bash
docker compose stop server
# 没有加密的
docker compose run --rm -T --no-deps server restore --force - < yaihub-2026-12-23.tar.gz
# 加密的。容器没有特权，要加 DAC_READ_SEARCH 才读得到你自己的私钥文件
docker compose run --rm -T --no-deps --cap-add DAC_READ_SEARCH -v "$PWD/backup.key:/backup.key:ro" \
  server restore --force --key /backup.key - < yaihub-….tar.gz.age
docker compose up -d
```

恢复后所有人要重新登录。备份之后才启动的副本会继续运行，并出现在事件里；确认不需要后，在节点详情里“清理旧容器”。恢复以前的旧备份不再自动删除，要自己清理。

备份要试过能恢复才算数，见 [恢复演练](ha.md#恢复演练)。

## 升级

顺序：**先控制面，再网关，最后节点代理。** 允许相差的版本见 [版本兼容](../dev/compatibility.md)。

```bash
# 控制面和网关：改 .env 里的 YAIHUB_IMAGE，然后
docker compose up -d
# 节点代理：逐台升级，引擎不会重启；新版本起不来时自动留在旧版本
yaihub node upgrade gpu-01 --image ghcr.io/yaibest/yaihub-node:<新版本>
```

升级前先备份。

## 驱动升级、重启机器

```bash
yaihub node drain gpu-01          # 副本先在别处就绪，再停这里的
yaihub node maintenance gpu-01
# 升级驱动、重启
yaihub node resume gpu-01
```

## 监控

- Prometheus 用控制面做服务发现，节点、网关、控制面都会自动出现，新加入的也一样。把 `<数据目录>/server/` 里的 `metrics.token` 和 `gateway/ca.crt` 复制过去，让运行 Prometheus 的用户能读到，再加上这一段：

  ```yaml
  scrape_configs:
    - job_name: yaihub
      authorization: { credentials_file: /etc/prometheus/metrics.token }
      http_sd_configs:
        - url: https://<控制面地址>:8080/api/v1/prometheus/targets
          authorization: { credentials_file: /etc/prometheus/metrics.token }
          tls_config: { ca_file: /etc/prometheus/ca.crt }   # 控制面用企业证书时去掉这一行
  ```

  这个令牌只能读指标，不能访问别的管理接口。有哪些指标见 [指标](../design/19-observability.md#1-指标)。端口被占用时，在 `.env` 里用 `YAIHUB_METRICS_PORT`（控制面）和 `YAIHUB_GATEWAY_METRICS_PORT`（网关）换掉。
- 看板和告警规则在 [deploy/monitoring](../../deploy/monitoring) 里，不用改就能用：
  - **看板**：在 Grafana 里选“导入”，上传 `grafana/` 里的三个文件。有多个 Prometheus 数据源时，在看板上方选。
  - **告警规则**：把 `alerts.yaml` 放到 Prometheus 的配置旁边，在配置里加一行 `rule_files: [alerts.yaml]`。有哪些告警、门槛是多少，见 [告警](../design/19-observability.md#4-现成的看板和告警)。
- 重要事件可以推送到企业微信、钉钉、飞书、邮件或 webhook，在“系统设置 → 通知与外送”里配置。先把机器人地址存成凭据。
- 事件、审计日志和请求记录可以外送到 Loki、OTLP 或 syslog，在“系统设置 → 通知与外送”里配置。syslog 用 `tls://` 或 `tcp://`：`udp://` 没有应答，对方忙的时候会丢。
- 平台自己的日志用 `docker compose logs`，已限制大小：每个文件 50 MB，最多 5 个。

## 多个团队共用

1. 在“资源池”里新建资源池，再到节点的“更多 → 节点设置”里给节点选资源池。
2. 在“项目”里新建项目，填卡数配额、可用的资源池和成员。在成员的菜单里指定一个项目管理员，以后加人、发应用密钥就由他来做。成员自己用的密钥在“我的密钥”里自己建；不想让他们自己建，就在项目页关掉。
3. 用公司账号登录：在“用户与角色 → 企业账号登录”里配置 OIDC 或 LDAP，以及用户组对应的角色和项目。只调用模型的人用“使用者”角色。想让全公司都能进来，再选默认角色和默认项目；不选的话，没匹配到用户组的人不能登录。人离开公司以后，他的个人密钥会自己停：LDAP 每 12 小时核对一遍；单点登录查不到对方的账号还在不在，靠“30 天没登录就暂停”，天数在同一页改。OIDC 的回调地址是 `https://<控制面>/api/v1/auth/oidc/callback`。各种系统怎么填见 [下面](#企业账号登录怎么填)。
4. 想限制一天或一个月一共用多少，就设额度：项目的由管理员在“项目”里定；每个人的由项目管理员在项目页定；密钥的在建密钥时定。三层都要够。算法见 [额度](../design/17-distribution.md#4-额度)；一天从几点开始，看“系统设置 → 平台”里的时区。
   一个应用后面有很多人在用、想分开看时，编辑它的密钥，打开“统计最终用户”，再让应用在请求里写上 `user`。标识是手机号、邮箱时选“只记哈希”。
5. 资源池要有自己的网关时，另起一个网关，加上 `--pool <资源池>`。

### 企业账号登录怎么填

没写的用默认值。保存后点“测试连接”，LDAP 可以填一个用户名，看他会得到什么角色和项目。

| 系统 | 要改的地方 |
|---|---|
| Active Directory | 用户过滤条件 `(&(objectClass=user)(sAMAccountName={username}))`，用户名属性 `sAMAccountName`；查找用的账号可以写成 `账号@域名` |
| AD 里组套着组 | 再填：在哪里查用户组 `DC=corp,DC=example,DC=com`（域的根），用户组过滤条件 `(member:1.2.840.113556.1.4.1941:={dn})`。不填时只认直接所在的组 |
| OpenLDAP | 没有开 `memberOf` 时，填“在哪里查用户组”，例如 `ou=groups,dc=example,dc=com` |
| Keycloak | 它默认不给用户组。在客户端里加一个 Group Membership 映射：Token Claim Name 填 `groups`，关掉 Full group path，不然组名前面会多一个 `/`，和规则对不上 |

## 更新目录

引擎出了新版本，不用升级平台，更新目录就行。模型配方、诊断规则和压测工具也在目录里。

1. 在“系统设置 → 平台 → 远程目录”里填地址和签名公钥。项目还没有正式发布过目录，公钥等第一次发布时写在这里；也可以按 [发布](../dev/release.md#只更新目录) 自己签一份给内部用。
2. 平台每天检查一次。有新内容时引擎页会提示，看过改动、确认后才生效。已有的部署不受影响。

没有外网时，见 [离线安装](../../deploy/offline/README.md#4-更新配方和目录)。

## 离线安装

见安装包里的说明，或 [deploy/offline](../../deploy/offline/README.md)。

## 卸载

GPU 节点先排空，再在控制台移除，然后 `docker rm -f yaihub-node`。确认不再需要模型缓存后，删除 `/var/lib/yaihub`。防火墙规则重启机器后就没了；想马上去掉，运行 `sudo nft delete table inet yaihub`。

控制节点：在安装目录里运行 `docker compose down`，确认不再需要数据后，删除数据目录。
