// SPDX-License-Identifier: Apache-2.0
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { ApiKey } from '../api/types.ts'
import { useNow } from '../lib/clock.ts'
import { dateTime, num } from '../lib/format.ts'
import { useUser } from '../lib/permissions.ts'
import { Ago, Btn, Code, Load, MenuItem, Note, PageHead, RowMenu } from '../ui/basic.tsx'
import { Check, Field, Input, Search, Toolbar, useSearch } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { ProjectField, ProjectFilter, useDefaultProject, useProjectScope } from '../ui/project.tsx'
import { DISABLED, ENABLED, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

/** 没有设置的不写；全都没有时写“不限”。 */
export const keyLimits = (k: Pick<ApiKey, 'rpm' | 'tpm' | 'ipm' | 'maxInflight' | 'maxSessions'>): string =>
  [k.rpm && `${num(k.rpm)} 请求/分钟`, k.tpm && `${num(k.tpm)} token/分钟`, k.ipm && `${num(k.ipm)} 张图片/分钟`, k.maxInflight && `在途 ${num(k.maxInflight)}`, k.maxSessions && `会话 ${num(k.maxSessions)}`].filter(Boolean).join('，') || '不限'

export function KeysPage() {
  const query = useQuery('api-keys', () => api('get', '/api-keys'))
  const now = useNow()
  const { many, filter } = useProjectScope()
  const match = useSearch()
  const [editing, setEditing] = useState<ApiKey | 'new'>()
  const revoke = async (k: ApiKey) => {
    const ok = await confirmDialog({
      title: `吊销密钥 ${k.name}？`,
      body: <p>使用它的调用方会立刻收到 401，不能恢复。{k.requestsToday ? `今天它已经发了 ${num(k.requestsToday)} 个请求。` : ''}</p>,
      confirm: '吊销',
      danger: true,
    })
    if (ok) await act(() => api('delete', '/api-keys/{id}', { path: { id: k.id } }), '已吊销')
  }
  return (
    <>
      <PageHead title="API 密钥" sub={<>调用方用 <code>Authorization: Bearer 密钥</code> 访问服务。密钥只在创建时显示一次。</>}>
        <Btn kind="primary" icon={Plus} need="key.write" onClick={() => setEditing('new')}>新建密钥</Btn>
      </PageHead>
      <Toolbar><Search label="搜索名称、归属人" /><ProjectFilter /></Toolbar>
      <Load query={query}>
        {(items) => (
          <ListTable items={filter(items).filter((k) => match(k.name, k.owner, k.project, k.prefix))} unit="个密钥" empty={items.length ? '没有符合条件的密钥' : '还没有 API 密钥'} head={<tr><th>名称</th>{many && <th>项目</th>}<th>密钥</th><th>状态</th><th>可访问的服务</th><th>限额</th><th>归属人</th><th>有效期</th><th>最近使用</th><th className="num">今日请求</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(k) => {
              const expired = Boolean(k.expiresAt) && Date.parse(k.expiresAt ?? '') < now
              return (
                <tr key={k.id}>
                  <td className="strong nowrap">{k.name}</td>
                  {many && <td className="small">{k.project}</td>}
                  <td className="mono small nowrap">{k.prefix}…</td>
                  <td><Status info={k.revoked ? { ...DISABLED, text: '已吊销' } : expired ? { ...WARN, text: '已过期' } : ENABLED} /></td>
                  <td className="small">{k.services?.length ? k.services.join('、') : many ? '本项目的全部服务' : '全部服务'}</td>
                  <td className="wrap">{keyLimits(k)}</td>
                  <td className="small">{k.owner || <span className="muted">未指定</span>}</td>
                  <td className="small muted nowrap">{k.expiresAt ? dateTime(k.expiresAt).slice(0, 10) : '长期'}</td>
                  <td className="small nowrap">{k.lastUsedAt ? <Ago at={k.lastUsedAt} /> : <span className="muted">从未使用</span>}</td>
                  <td className="num">{num(k.requestsToday)}</td>
                  <td className="actions">{!k.revoked && <RowMenu name={k.name}><MenuItem need="key.write" project={k.project} onClick={() => setEditing(k)}>编辑</MenuItem><MenuItem danger need="key.write" project={k.project} onClick={() => revoke(k)}>吊销</MenuItem></RowMenu>}</td>
                </tr>
              )
            }}
          </ListTable>
        )}
      </Load>
      {editing && <KeyDialog current={editing === 'new' ? undefined : editing} onClose={() => setEditing(undefined)} />}
    </>
  )
}

/** 日期输入框里的日子，当天结束时过期（按浏览器时区）。 */
export const endOfDay = (day: string): string | null => (day ? new Date(`${day}T23:59:59`).toISOString() : null)
const toDay = (at: string | null | undefined): string => {
  if (!at) return ''
  const d = new Date(at)
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}

export function KeyDialog({ current, onClose }: { current?: ApiKey; onClose: () => void }) {
  const services = useServices().data ?? []
  const user = useUser()
  const [name, setName] = useState(current?.name ?? '')
  const [owner, setOwner] = useState(current?.owner ?? user.name)
  const [day, setDay] = useState(toDay(current?.expiresAt))
  const [limits, setLimits] = useState({ rpm: String(current?.rpm ?? 0), tpm: String(current?.tpm ?? 0), ipm: String(current?.ipm ?? 0), maxInflight: String(current?.maxInflight ?? 0), maxSessions: String(current?.maxSessions ?? 0) })
  const fallback = useDefaultProject('key.write')
  const [picked, setProject] = useState(current?.project)
  const project = picked ?? fallback
  const count = (text: string) => Math.max(0, Math.floor(Number(text) || 0))
  const limit = (label: string, key: keyof typeof limits) => (
    <Field label={label}><Input type="number" min={0} value={limits[key]} onChange={(e) => setLimits({ ...limits, [key]: e.target.value })} /></Field>
  )
  const [some, setSome] = useState(Boolean(current?.services?.length))
  const [chosen, setChosen] = useState<string[]>(current?.services ?? [])
  const [created, setCreated] = useState('')
  // 其他项目的服务也能写进来，但不常用，所以只列本项目的
  const names = [...new Set([...services.filter((s) => !s.project || s.project === project).map((s) => s.name), ...chosen])]
  const save = () => act(async () => {
    const body = {
      name: name.trim(),
      version: current?.version,
      owner: owner.trim() || undefined,
      services: some ? chosen : [],
      expiresAt: endOfDay(day),
      project: project || undefined,
      rpm: count(limits.rpm),
      tpm: count(limits.tpm),
      ipm: count(limits.ipm),
      maxInflight: count(limits.maxInflight),
      maxSessions: count(limits.maxSessions),
    }
    if (current) {
      await api('put', '/api-keys/{id}', { path: { id: current.id }, body })
      onClose()
    } else setCreated((await api('post', '/api-keys', { body })).key)
  }, current ? '已保存' : undefined, onClose)
  if (created) {
    return (
      <Modal title="密钥已创建" onClose={onClose}>
        <div className="mt"><Code text={created} /></div>
        <Note status={WARN}>只显示这一次，关闭后无法再看到。请现在保存好。</Note>
        <ModalFoot><Btn kind="primary" onClick={onClose}>已保存，关闭</Btn></ModalFoot>
      </Modal>
    )
  }
  return (
    <Modal title={current ? `编辑 ${current.name}` : '新建 API 密钥'} onClose={onClose}>
      <div className="grid2">
        <Field label="名称"><Input value={name} onChange={(e) => setName(e.target.value)} placeholder="客服系统" /></Field>
        <Field label="归属人"><Input value={owner} onChange={(e) => setOwner(e.target.value)} /></Field>
        <Field label="有效期至（留空为长期）"><Input type="date" value={day} onChange={(e) => setDay(e.target.value)} /></Field>
        <ProjectField value={project} onChange={(next) => { setProject(next); setChosen([]) }} fixed={Boolean(current)} need="key.write" />
      </div>
      <h3 className="subhead">限额（0 为不限）</h3>
      <div className="grid2">
        {limit('每分钟请求数', 'rpm')}
        {limit('每分钟 token 数', 'tpm')}
        {limit('每分钟图片张数', 'ipm')}
        {limit('在途请求数', 'maxInflight')}
        {limit('实时会话数', 'maxSessions')}
      </div>
      <Check checked={some} onChange={setSome}>只允许访问指定的服务</Check>
      {some && <div className="inset">{names.map((n) => <Check key={n} checked={chosen.includes(n)} onChange={(on) => setChosen(on ? [...chosen, n] : chosen.filter((x) => x !== n))}>{n}</Check>)}{names.length === 0 && '还没有服务'}</div>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="key.write" project={project} disabled={!name.trim() || (some && chosen.length === 0)} onClick={save}>{current ? '保存' : '创建'}</Btn></ModalFoot>
    </Modal>
  )
}
