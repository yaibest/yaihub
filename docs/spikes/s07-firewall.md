# S-07 主机防火墙

**结论：用 nftables 单独建一张表，能只放行网关，与 Docker 自己的规则互不影响。**

日期：2026-12-23。环境：dind 容器里的 Docker 29，两台主机角色（网关、其他主机）各一个容器。

## 规则

```
table inet yaihub {
  set allowed4 { type ipv4_addr; flags interval; }
  set allowed6 { type ipv6_addr; flags interval; }
  chain input {
    type filter hook input priority filter - 10; policy accept;
    tcp dport 20000-29999 iif lo accept
    tcp dport 20000-29999 ip saddr @allowed4 accept
    tcp dport 20000-29999 ip6 saddr @allowed6 accept
    tcp dport 20000-29999 drop
  }
}
```

- 默认策略是 accept，只处理副本端口；主机的其他端口一律不碰。
- 优先级比 filter 小 10，先于 firewalld、ufw 执行。nftables 里一张表的 accept 不能盖过另一张表的 drop：主机自己的防火墙仍可能拦住网关，连通性检查会发现。
- 副本用主机网络，流量走 input 链；Docker 的规则在 nat 和 forward 链，两边不相交。

## 实测

| 场景 | 结果 |
|---|---|
| 网关地址访问副本端口 | 通 |
| 其他主机访问副本端口 | 超时 |
| 本机访问 | 通 |
| 发布了端口的普通容器 | 不受影响 |

## 做法

- 规则写在主机内核里，节点代理停掉不会让它消失（重启后规则还在，由节点代理的集成测试验证）。节点代理每次启动和每次调和都核对一遍，内容不同才整表替换，替换是一个事务，没有空档。
- 允许的来源由控制面下发：网关上报的地址，加上设置里额外写的来源。列表为空时全部拒绝，不会敞开。
- 直接监听主机端口的程序，端口落在区间里就会被拦住；Docker 发布的端口不走 input 链，不受影响。怎么避免误伤见 [13](../design/13-node-agent.md#端口)。
- 需要主机网络命名空间和 `NET_ADMIN`。
- 主机重启后，规则由节点代理重新写入；副本容器不会自己先启动，因为重启策略是“不自动重启”。
