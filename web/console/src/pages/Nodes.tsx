// SPDX-License-Identifier: Apache-2.0
import { Plus } from 'lucide-react'
import { useEffect, useState } from 'react'
import { api } from '../api/client.ts'
import { useNodes } from '../api/hooks.ts'
import type { Node, Schemas } from '../api/types.ts'
import { useNow } from '../lib/clock.ts'
import { busy, bytes, duration, gib } from '../lib/format.ts'
import { go, href, useRoute } from '../lib/router.ts'
import { Ago, Btn, Code, Load, Note, PageHead, Spinner } from '../ui/basic.tsx'
import { errorText, Modal, ModalFoot } from '../ui/dialog.tsx'
import { BAD, nodeStatus, OK, Status } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'
import { UpgradeCard, UpgradesDialog } from './Upgrades.tsx'
import { Search, Toolbar, useSearch } from '../ui/form.tsx'

export const deviceSummary = (node: Node): string => {
  const counts = Map.groupBy(node.devices, (d) => d.model)
  return [...counts].map(([model, list]) => `${model} ×\u00a0${list.length}`).join('、') || '没有检测到加速卡'
}

export function NodesPage() {
  const query = useNodes()
  const wantsAdd = useRoute().query.has('add')
  const [adding, setAdding] = useState(wantsAdd)
  const [upgrading, setUpgrading] = useState(false)
  const match = useSearch()
  return (
    <>
      <Load query={query}>
        {(nodes) => (
          <>
            <PageHead
              title={nodes.length ? `${nodes.length} 台节点，${nodes.reduce((n, x) => n + x.devices.length, 0)} 张加速卡` : '节点'}
              sub="节点代理主动连接控制面，节点不需要开放管理端口。"
            >
              <Btn need="node.upgrade" disabled={nodes.length === 0} onClick={() => setUpgrading(true)}>升级节点代理</Btn>
              <Btn kind="primary" icon={Plus} need="node.add" onClick={() => setAdding(true)}>添加节点</Btn>
            </PageHead>
            <UpgradeCard />
            {nodes.length > 0 && <Toolbar><Search label="搜索名字、地址、型号" /></Toolbar>}
            <ListTable items={nodes.filter((n) => match(n.name, n.dataAddress, n.pool, deviceSummary(n)))} unit="台节点" empty={nodes.length ? '没有符合条件的节点' : '还没有节点。点“添加节点”，在机器上执行一条命令即可加入。'} head={<tr><th>节点</th><th>资源池</th><th>状态</th><th>加速卡</th><th>每张卡的显存</th><th className="num">在用</th><th>标签</th><th>心跳</th></tr>}>
              {(n) => (
                <tr key={n.name} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('nodes', n.name))}>
                  <td><a className="entity" href={href('nodes', n.name)}>{n.name}</a><div className="small muted">{n.dataAddress}</div></td>
                  <td className="small">{n.pool ?? 'default'}</td>
                  <td><Status info={nodeStatus(n)} />{n.busy && <div className="small muted">{n.busy}</div>}</td>
                  <td>{deviceSummary(n)}<div className="small muted nowrap">驱动 {n.inventory?.driverVersion ?? '—'} · CUDA {n.inventory?.maxCuda ?? '—'}</div></td>
                  <td>
                    {n.state === 'lost' ? <span className="muted small">状态未知</span> : (
                      <div className="columns-mini">
                        {n.devices.map((d) => (
                          <span key={d.uuid} title={`卡 ${d.index} · ${gib(d.memoryUsedBytes ?? 0)} / ${gib(d.memoryBytes)}`}>
                            <i style={{ height: `${((d.memoryUsedBytes ?? 0) / d.memoryBytes) * 100}%` }} />
                          </span>
                        ))}
                      </div>
                    )}
                  </td>
                  <td className="num">{n.devices.filter(busy).length} / {n.devices.length}</td>
                  <td><div className="row gap-1! nowrap">{Object.entries(n.labels ?? {}).map(([k, v]) => <span className="tag" key={k}>{k}={v}</span>)}</div></td>
                  <td className="small muted nowrap"><Ago at={n.lastSeen} /></td>
                </tr>
              )}
            </ListTable>
            {upgrading && <UpgradesDialog nodes={nodes} onClose={() => setUpgrading(false)} />}
            {adding && <AddNodeDialog known={nodes} onClose={() => { setAdding(false); if (wantsAdd) go(href('nodes')) }} />}
          </>
        )}
      </Load>
    </>
  )
}

function AddNodeDialog({ known, onClose }: { known: readonly Node[]; onClose: () => void }) {
  // 打开弹窗时已有的节点；之后出现的就是新加入的
  const [before] = useState(() => new Set(known.map((n) => n.name)))
  const [token, setToken] = useState<Schemas['NodeToken']>()
  const [error, setError] = useState('')
  const [round, setRound] = useState(0)
  const now = useNow()
  useEffect(() => {
    let live = true
    api('post', '/node-tokens', { body: { ttlMinutes: 60 } }).then(
      (value) => live && setToken(value),
      (e: unknown) => live && setError(errorText(e)),
    )
    return () => {
      live = false
    }
  }, [round])
  const joined = known.filter((n) => !before.has(n.name))
  const left = token ? (Date.parse(token.expiresAt) - now) / 1000 : 0
  return (
    <Modal title="添加节点" onClose={onClose}>
      <p className="hint" >在要加入的机器上执行下面这条命令。机器上需要先装好 Docker、NVIDIA 驱动和 NVIDIA Container Toolkit。</p>
      {error && <Note status={BAD}>{error}</Note>}
      {token ? <Code text={token.command} /> : !error && <Spinner />}
      {token && (
        <div className="row small muted mt">
          {left > 0 ? `令牌还有 ${duration(left)}有效，只能使用一次。` : '令牌已过期。'}
          <Btn small onClick={() => { setToken(undefined); setError(''); setRound(round + 1) }}>重新生成</Btn>
        </div>
      )}
      <p className="hint">节点代理需要访问 Docker socket 来启动引擎容器，这相当于该机器的 root 权限。引擎容器本身不使用特权模式。</p>
      <div className="inset" role="status">
        {joined.length === 0 ? <span className="row"><Spinner />等待节点连接…</span> : joined.map((n) => (
          <div key={n.name}>
            <Status info={{ ...OK, text: `${n.name} 已连接` }} />
            <div className="small">{deviceSummary(n)} · 驱动 {n.inventory?.driverVersion ?? '—'} · CUDA {n.inventory?.maxCuda ?? '—'} · 磁盘剩余 {bytes(n.inventory?.disk?.freeBytes)}</div>
            <a className="small" href={href('nodes', n.name)}>查看节点</a>
          </div>
        ))}
      </div>
      <ModalFoot><Btn onClick={onClose}>{joined.length ? '完成' : '关闭'}</Btn></ModalFoot>
    </Modal>
  )
}
