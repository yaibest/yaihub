// SPDX-License-Identifier: Apache-2.0
// 分批升级节点代理：先升级第一批，人工确认后再升级其余节点。
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useQuery } from '../api/query.ts'
import type { Node } from '../api/types.ts'
import { Ago, Btn, Callout, Note } from '../ui/basic.tsx'
import { Check, Field, Input, Select } from '../ui/form.tsx'
import { act, Modal, ModalFoot } from '../ui/dialog.tsx'
import { Status, UPGRADE_NODE_STATUS, UPGRADE_STATUS, WARN } from '../ui/status.tsx'

const ACTIVE = ['canary', 'waiting', 'rolling']
const useUpgrades = () => useQuery('node-upgrades', () => api('get', '/node-upgrades'))

/** 正在进行的，或者最近一次停下的升级；成功和取消的不再占地方。 */
export function UpgradeCard() {
  const u = useUpgrades().data?.[0]
  if (!u || !(ACTIVE.includes(u.state) || u.state === 'failed')) return null
  const run = (action: 'continue' | 'cancel', done: string) => act(() => api('post', '/node-upgrades/{id}/actions', { path: { id: u.id }, body: { action } }), done)
  const finished = u.nodes.filter((n) => n.state === 'done').length
  return (
    <Callout tone={u.state === 'failed' || u.state === 'waiting' ? 'warn' : 'info'} status={UPGRADE_STATUS[u.state]} title={`升级节点代理：${UPGRADE_STATUS[u.state].text}`}>
      <p>目标镜像 <code>{u.image}</code>，已完成 {finished} / {u.nodes.length} 台。<Ago at={u.createdAt} />开始{u.createdBy && ` · ${u.createdBy}`}</p>
      {u.state === 'waiting' && <p>第一批已经升级。请确认这些节点上的副本和指标正常，再继续升级其余节点。</p>}
      <details className="mt small" open={u.state !== 'rolling'}>
        <summary>每台节点</summary>
        {u.nodes.map((n) => (
          <div className="item" key={n.node}>
            <span><b>{n.node}</b> {n.canary && <span className="tag">第一批</span>}{n.message && <div className="muted">{n.message}</div>}</span>
            <Status info={UPGRADE_NODE_STATUS[n.state]} />
          </div>
        ))}
      </details>
      {ACTIVE.includes(u.state) && (
        <div className="row mt">
          {u.state === 'waiting' && <Btn small kind="primary" need="node.upgrade" onClick={() => run('continue', '继续升级其余节点')}>一切正常，继续升级</Btn>}
          <Btn small kind="ghost" need="node.upgrade" onClick={() => run('cancel', '已取消，没开始的节点不再升级')}>取消</Btn>
        </div>
      )}
    </Callout>
  )
}

export function UpgradesDialog({ nodes, onClose }: { nodes: readonly Node[]; onClose: () => void }) {
  const [image, setImage] = useState('')
  const [chosen, setChosen] = useState<string[]>(() => nodes.filter((n) => n.state !== 'lost').map((n) => n.name))
  const [canary, setCanary] = useState('')
  const running = (useUpgrades().data ?? []).some((u) => ACTIVE.includes(u.state))
  const first = chosen.includes(canary) ? canary : (chosen[0] ?? '')
  const save = async () => {
    const ok = await act(() => api('post', '/node-upgrades', { body: { image: image.trim(), nodes: chosen, canary: [first] } }), '开始升级第一台')
    if (ok) onClose()
  }
  return (
    <Modal title="升级节点代理" onClose={onClose}>
      <p className="mt">先升级一台，确认正常后再升级其余节点。新节点代理会接管现有的引擎容器，引擎不重启，推理不中断。</p>
      <Field label="新镜像"><Input value={image} placeholder="ghcr.io/yaibest/yaihub-node:0.2.0" onChange={(e) => setImage(e.target.value)} /></Field>
      <div className="inset">
        {nodes.map((n) => (
          <Check key={n.name} disabled={n.state === 'lost'} checked={chosen.includes(n.name)} onChange={(on) => setChosen(on ? [...chosen, n.name] : chosen.filter((x) => x !== n.name))}>
            {n.name} <span className="muted">{n.state === 'lost' ? '失联，不能升级' : `现在是 ${n.agentVersion ?? '未知版本'}`}</span>
          </Check>
        ))}
      </div>
      <Field label="先升级哪一台"><Select value={first} onChange={(e) => setCanary(e.target.value)}>{chosen.map((n) => <option key={n}>{n}</option>)}</Select></Field>
      {running && <Note status={WARN}>已经有一次升级在进行，先等它结束或取消。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="node.upgrade" disabled={!image.trim() || chosen.length === 0 || running} onClick={save}>开始升级</Btn></ModalFoot>
    </Modal>
  )
}
