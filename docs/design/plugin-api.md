# 设备插件接口（版本 1）

**设备插件是节点代理启动的一个独立进程，用逐行 JSON 通信。** 接入一种新的加速卡，只需要写一个实现四个调用的程序，语言不限。

类型定义以 [protocol.go](../../internal/plugin/protocol.go) 为准，完整的例子见 [假设备插件](../../test/fake-device-plugin/main.go)。为什么这样设计，见 [ADR 0004](../adr/0004-go-node-agent-with-device-plugins.md)。

## 通信

- 节点代理把请求写到插件的标准输入，插件把响应写到标准输出。每行一个 JSON，不换行。
- 日志写到标准错误。标准输出只能写响应。
- 请求一次一个，插件不需要处理并发。标准输入关闭时，插件应当退出。

```json
{"id":1,"version":1,"method":"inventory"}
{"id":1,"result":{"vendor":"example","devices":[]}}
{"id":2,"version":1,"method":"allocate","params":{"uuids":["GPU-1"]}}
{"id":2,"error":"没有这张卡"}
```

- `id` 原样带回。
- `error` 写给用户看，说清楚发生了什么、怎么修。
- 不支持请求里的 `version` 时，返回 `error`。

## 四个调用

| 调用 | 频率 | 超时 | 返回 |
|---|---|---|---|
| `inventory` | 约每 10 秒 | 30 秒 | 厂商、驱动版本、设备列表、卡间连接、接入前检查 |
| `health` | 约每 10 秒 | 10 秒 | 每张卡的健康结论和原因 |
| `metrics` | 每 5 秒 | 5 秒 | 显存、利用率、温度、功耗、频率 |
| `allocate` | 启动副本和检查注入时 | 10 秒 | 怎么把指定的卡交给容器 |

### `inventory`

- `uuid` 必须全局唯一，重启后不变。节点代理用它识别卡。
- `numaNode` 是主机的 NUMA 节点编号。
- `checks` 是厂商特有的接入前检查，例如工具包是否安装。每项带结论，失败时在 `fix` 里写修复办法。
- 卡开启了切分（例如 MIG）时：整卡照常列出，`migEnabled` 为真；每个切片另列一个设备，`migParent` 填整卡的 `uuid`，`memoryBytes` 是切片自己的显存。
- `commTest` 可选，描述通信测试。`pattern` 是从输出里取带宽的正则（带一个捕获组），`unit` 是单位。`image` 为空时，由管理员在配置 `commTestImage` 里指定。
  - `command`：单机多卡测试的命令。没有时跳过。
  - `launch`、`worker`：多机测试的命令，0 号节点执行 `launch`，其余执行 `worker`。`launch` 负责等其他节点就绪，结束时让 `worker` 退出。

多机测试的容器用主机网络，里面有这些内容：

| 名字 | 内容 |
|---|---|
| `/yaihub/comm/hosts` | 全部节点的地址，每行一个，第一行是 0 号 |
| `/yaihub/comm/key`、`authorized_keys`、`known_hosts` | 一次性的 SSH 密钥。同一个密钥既用于登录，也用作服务端的主机密钥 |
| `YAIHUB_COMM_RANK`、`YAIHUB_COMM_ADDRESS`、`YAIHUB_COMM_PORT` | 本节点的编号、地址，以及分布式区间里放行给其他节点的端口 |
| `YAIHUB_COMM_DEVICES` | 每个节点参加测试的卡数 |

### `health`

- `health` 取 `healthy`、`degraded`、`faulty`。判断规则由插件负责，节点代理不解释错误码。
- 盘点里有、健康结果里没有的卡，按“检测不到”处理，等同故障。
- 不能因为一张卡出错就让整个调用失败。

### `metrics`

- `devices` 是每张卡的指标，切片也要列出。
- `processes` 可选，是每个进程在每张卡上占用的显存，用来核对共享一张卡的副本有没有超出预算。`pid` 是主机上的进程号；知道容器标识时可以改填 `container`。读不到时不要返回，节点代理就不做判断。

### `allocate`

跨节点副本和多机通信测试的请求带有 `comm`：`interface` 是通信网卡，`rdma` 表示要不要用 RDMA，`rdmaDevices` 是指定的 RDMA 设备（空表示自己选），`gidIndex` 是 RoCE 的 GID 编号。插件据此返回通信库的环境变量和 RDMA 设备文件。用 NCCL 的插件可以直接调用 [comm.go](../../internal/plugin/comm.go) 里的 `AddComm`。

节点代理按下面的顺序使用返回值：

1. `cdi`：CDI 设备名，例如 `nvidia.com/gpu=<UUID>`。Docker 能识别时用它。
2. `request`：Docker 设备驱动的请求，相当于 `--gpus`。Docker 没有打开 CDI 时用它。
3. `devices`、`mounts`、`env`：设备文件、只读挂载、环境变量。没有前两种方式的厂商用这些；也可以和前两种一起返回。
4. `defaultEnv`：环境变量，但环境配置和部署里的同名变量可以覆盖它。通信库的参数放在这里。`env` 则不能被覆盖。

插件不能要求特权模式，节点代理始终不会使用它。

## 进程管理

- 插件随第一次调用启动，之后一直运行。
- 调用超时，节点代理杀掉插件和它的子进程，下一次调用时重新启动。
- 连续 3 次超时，本节点的卡都标为故障；恢复响应后自动取消。正在运行的引擎不受影响。
- 插件只能看到这些环境变量：`PATH`、`LD_LIBRARY_PATH`、`HOME`、`HOST_PROC`、`HOST_SYS`，以及以 `YAIHUB_PLUGIN_` 开头的变量。读取主机的 `/proc`、`/sys` 时，用 `HOST_PROC`、`HOST_SYS` 给出的路径。

## 安装

- 把可执行文件命名为 `yaihub-plugin-<名字>`，放在节点代理程序的同一目录，用 `--device-plugin <名字>` 选择。
- 也可以给出完整路径：`--device-plugin /路径/插件`。

## 兼容规则

- 同一版本只增加字段，不修改、不删除已有字段。
- 收到不认识的字段时忽略。
- 不兼容的修改要提高版本号。
