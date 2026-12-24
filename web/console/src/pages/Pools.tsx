// SPDX-License-Identifier: Apache-2.0
// 资源池：一组节点，有自己的环境配置和网关。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { usePools, useSecrets } from '../api/hooks.ts'
import { useFreshQuery, useQuery } from '../api/query.ts'
import type { Pool } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { num } from '../lib/format.ts'
import { go, href } from '../lib/router.ts'
import { badPair } from '../lib/text.ts'
import { Btn, Code, Empty, Load, Meter, Note, PageHead, Panel } from '../ui/basic.tsx'
import { Field, Input } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { EnvSettingsForm, fromEnvForm, toEnvForm } from '../ui/EnvSettingsForm.tsx'
import { WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

const Used = ({ pool }: { pool: Pool }) => (
  <span className="row tight"><Meter value={pool.devices ? pool.devicesUsed / pool.devices : 0} width={80} label="加速卡占用" /><span className="num">{num(pool.devicesUsed)} / {num(pool.devices)} 张</span></span>
)

export function PoolsPage() {
  const query = usePools()
  const [creating, setCreating] = useState(false)
  return (
    <>
      <PageHead title="资源池" sub="一组节点，用来隔离不同用途。每台节点属于一个资源池，项目可以限定只用哪些资源池。">
        <Btn kind="primary" icon={Plus} need="pool.write" onClick={() => setCreating(true)}>新建资源池</Btn>
      </PageHead>
      <Load query={query}>
        {(items) => (
          <ListTable items={items} unit="个资源池" empty="还没有资源池" head={<tr><th>资源池</th><th>加速卡在用</th><th className="num">节点</th><th>限定使用它的项目</th><th>自己的网关</th></tr>}>
            {(p) => (
              <tr key={p.name} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('pools', p.name))}>
                <td><a className="entity" href={href('pools', p.name)}>{p.name}</a><div className="small muted">{p.description}</div></td>
                <td><Used pool={p} /></td>
                <td className="num">{num(p.nodes.length)}</td>
                <td className="small">{p.projects?.join('、') || <span className="muted">没有</span>}</td>
                <td className="small">{p.gateways?.length ? `${p.gateways.length} 个已连接` : <span className="muted">用公共网关</span>}</td>
              </tr>
            )}
          </ListTable>
        )}
      </Load>
      {creating && <Modal title="新建资源池" size="lg" onClose={() => setCreating(false)}><PoolForm onClose={() => setCreating(false)} /></Modal>}
    </>
  )
}

export function PoolPage({ name }: { name: string }) {
  const query = useQuery(`pool/${name}`, () => api('get', '/pools/{name}', { path: { name } }))
  const [editing, setEditing] = useState(false)
  return (
    <Load query={query}>
      {(p) => {
        const blocked = name === 'default' ? '默认资源池不能删除' : p.nodes.length ? '里面还有节点，先移到其他资源池' : p.projects?.length ? '还有项目限定使用它' : undefined
        const remove = async () => {
          const ok = await confirmDialog({ title: `删除资源池 ${name}？`, body: <p>它的环境配置会一起删除。</p>, confirm: '删除', danger: true })
          if (ok && (await act(() => api('delete', '/pools/{name}', { path: { name } }), '已删除'))) go(href('pools'))
        }
        return (
          <>
            <PageHead crumb={{ to: href('pools'), text: '资源池' }} title={p.name} sub={p.description} facts={[['加速卡在用', <Used key="u" pool={p} />], ['限定使用它的项目', p.projects?.join('、') || '没有'], ['网关地址', p.gatewayAddress || '用公共网关']]}>
              <Btn need="pool.write" onClick={() => setEditing(true)}>编辑</Btn>
              <Btn need="pool.write" kind="danger" disabled={blocked !== undefined} title={blocked} onClick={remove}>删除</Btn>
            </PageHead>
            <Panel title="节点" note="在节点的“更多 → 节点设置”里改节点属于哪个资源池">
              {p.nodes.length === 0 ? <Empty>还没有节点</Empty> : p.nodes.map((n) => <div className="item" key={n}><a className="entity" href={href('nodes', n)}>{n}</a></div>)}
            </Panel>
            <Panel title="自己的网关" note="只转发到完全在这个资源池里的副本">
              {p.gateways?.length ? p.gateways.map((g) => <div className="item" key={g}><b>{g}</b><span className="small muted">已连接</span></div>) : <p className="small muted">还没有。启动网关时加上下面的参数即可；加入方式和公共网关相同。</p>}
              <div className="mt"><Code text={`yaihub gateway --pool ${p.name}`} /></div>
            </Panel>
            {editing && <Modal title={`编辑资源池 ${name}`} size="lg" onClose={() => setEditing(false)}><EditPool name={name} onClose={() => setEditing(false)} /></Modal>}
          </>
        )
      }}
    </Load>
  )
}

function EditPool({ name, onClose }: { name: string; onClose: () => void }) {
  const { query, generation, reload } = useFreshQuery(`pool/${name}`, () => api('get', '/pools/{name}', { path: { name } }))
  return <Load query={query}>{(p) => <PoolForm key={generation} current={p} onReload={reload} onClose={onClose} />}</Load>
}

function PoolForm({ current, onReload, onClose }: { current?: Pool; onReload?: () => void; onClose: () => void }) {
  const secrets = useSecrets().data ?? []
  const [name, setName] = useState(current?.name ?? '')
  const [description, setDescription] = useState(current?.description ?? '')
  const [gatewayAddress, setGateway] = useState(current?.gatewayAddress ?? '')
  const [form, setForm] = useState(() => toEnvForm(current?.settings))
  const bad = badPair(form.env) ?? badPair(form.rewrites)
  const save = async () => {
    const body = { name: name.trim(), version: current?.version, description: description.trim(), gatewayAddress: gatewayAddress.trim(), settings: fromEnvForm(form) }
    const ok = await act(
      () => current ? api('put', '/pools/{name}', { path: { name: current.name }, body }) : api('post', '/pools', { body }),
      current ? '已保存' : `已创建资源池 ${body.name}`,
      onReload,
    )
    if (ok) onClose()
  }
  return (
    <>
      <div className="grid2">
        <Field label="名字"><Input value={name} disabled={Boolean(current)} placeholder="prod" onChange={(e) => setName(e.target.value)} /></Field>
        <Field label="说明"><Input value={description} onChange={(e) => setDescription(e.target.value)} /></Field>
      </div>
      <Field label="网关地址（可选）" hint="这个资源池有自己的网关时填，给调用方看。"><Input value={gatewayAddress} placeholder="https://ai-prod.corp:8000" onChange={(e) => setGateway(e.target.value)} /></Field>
      <details className="mt">
        <summary>环境配置（留空的项沿用全局设置）</summary>
        <div className="mt"><EnvSettingsForm level="pool" form={form} onChange={setForm} secrets={secrets} /></div>
      </details>
      {bad && <Note status={WARN}>“{bad}”应写成“键=值”。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="pool.write" disabled={Boolean(bad) || !NAME_RULE.test(name.trim())} onClick={save}>{current ? '保存' : '创建'}</Btn></ModalFoot>
    </>
  )
}
