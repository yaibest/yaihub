// SPDX-License-Identifier: Apache-2.0
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useProjects } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Role, ServiceAccount, ServiceToken } from '../api/types.ts'
import { useNow } from '../lib/clock.ts'
import { ago, dateTime } from '../lib/format.ts'
import { ROLE_LABEL } from '../lib/permissions.ts'
import { Btn, Code, Load, MenuItem, Note, RowMenu } from '../ui/basic.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { Check, Choices, Field, FieldGroup, Input, Search, Select, Toolbar, useSearch } from '../ui/form.tsx'
import { DISABLED, ENABLED, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

const DAY = 86_400_000
const MAX_TOKENS = 2
const VALIDITY = [30, 90, 180, 365] as const

/** 过期的、快过期的写清楚：令牌一过期，流水线就停了。 */
export function expiry(at: string, now: number): { text: string; state: 'expired' | 'soon' | 'ok' } {
  const left = Date.parse(at) - now
  if (left <= 0) return { text: '已过期', state: 'expired' }
  const days = Math.floor(left / DAY)
  return { text: days ? `还有 ${days} 天到期` : '不到 1 天就到期', state: days < 14 ? 'soon' : 'ok' }
}

const used = (t: ServiceToken, now: number): string => (t.lastUsedAt ? `${ago(t.lastUsedAt, now)}用过` : '还没用过')

export function ServiceAccountsTab({ creating, onCreated }: { creating: boolean; onCreated: () => void }) {
  const query = useQuery('service-accounts', () => api('get', '/service-accounts'))
  const now = useNow()
  const match = useSearch()
  const [editing, setEditing] = useState<ServiceAccount>()
  const [tokens, setTokens] = useState<string>()
  const remove = async (a: ServiceAccount) => {
    const ok = await confirmDialog({ title: `删除服务账号 ${a.name}？`, body: <p>它的令牌马上失效，用它的流水线和脚本会收到 401。审计日志里的记录会保留。</p>, confirm: '删除', danger: true })
    if (ok) await act(() => api('delete', '/service-accounts/{name}', { path: { name: a.name } }), '已删除')
  }
  const managed = query.data?.find((a) => a.name === tokens)
  return (
    <>
      <Toolbar><Search label="搜索名字、说明、项目" /></Toolbar>
      <Load query={query}>
        {(items) => (
          <ListTable items={items.filter((a) => match(a.name, a.description, ...(a.projects ?? [])))} unit="个服务账号" empty={items.length ? '没有符合条件的服务账号' : '还没有服务账号。发布流水线、脚本用它调用管理接口，不用人的账号'} head={<tr><th>名字</th><th>角色</th><th>项目</th><th>令牌</th><th>状态</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(a) => (
              <tr key={a.name}>
                <td><span className="strong">{a.name}</span>{a.description && <div className="small muted">{a.description}</div>}</td>
                <td>{ROLE_LABEL[a.role]}</td>
                <td className="small">{a.allProjects ? '全部项目' : a.projects?.map((p) => (a.adminProjects?.includes(p) ? `${p}（项目管理员）` : p)).join('、') || <span className="muted">没有项目，什么都管不了</span>}</td>
                <td className="small">
                  {a.tokens.map((t) => {
                    const e = expiry(t.expiresAt, now)
                    return <div key={t.id} className="nowrap">{e.state === 'ok' ? e.text : <Status info={{ ...WARN, text: e.text }} />}<span className="muted"> · {used(t, now)}</span></div>
                  })}
                  {!a.tokens.length && <span className="muted">还没有令牌</span>}
                </td>
                <td><Status info={a.disabled ? DISABLED : ENABLED} /></td>
                <td className="actions"><RowMenu name={a.name}><MenuItem onClick={() => setTokens(a.name)}>管理令牌</MenuItem><MenuItem onClick={() => setEditing(a)}>编辑</MenuItem><MenuItem danger onClick={() => remove(a)}>删除</MenuItem></RowMenu></td>
              </tr>
            )}
          </ListTable>
        )}
      </Load>
      {(creating || editing) && <AccountDialog current={editing} onClose={(made) => { onCreated(); setEditing(undefined); setTokens(made) }} />}
      {managed && <TokensDialog account={managed} onClose={() => setTokens(undefined)} />}
    </>
  )
}

const ROLES: readonly (readonly [Role, string])[] = [
  ['operator', '管理这些项目里的部署和服务，适合发布流水线。'],
  ['viewer', '只能查看，适合对账、巡检的脚本。'],
]

/** 新建成功时把名字交给 onClose，接着就去建令牌。 */
function AccountDialog({ current, onClose }: { current?: ServiceAccount; onClose: (made?: string) => void }) {
  const [name, setName] = useState(current?.name ?? '')
  const [description, setDescription] = useState(current?.description ?? '')
  const [role, setRole] = useState<Role>(current?.role ?? 'operator')
  // 没有默认值：少选一项就管到全部项目，是最容易出的错
  const [scope, setScope] = useState<'some' | 'all' | ''>(current ? (current.allProjects ? 'all' : 'some') : '')
  const [projects, setProjects] = useState<string[]>(current?.projects ?? [])
  const [managed, setManaged] = useState<string[]>(current?.adminProjects ?? [])
  const [disabled, setDisabled] = useState(current?.disabled ?? false)
  const all = useProjects().data ?? []
  const save = async () => {
    const body = { name: name.trim(), description: description.trim() || undefined, role, disabled, ...(scope === 'all' ? { allProjects: true } : { projects, adminProjects: managed.filter((p) => projects.includes(p)) }) }
    const ok = await act(() => current ? api('put', '/service-accounts/{name}', { path: { name: current.name }, body }) : api('post', '/service-accounts', { body }), current ? '已保存' : undefined, () => onClose())
    if (ok) onClose(current ? undefined : body.name)
  }
  return (
    <Modal title={current ? `编辑 ${current.name}` : '新建服务账号'} onClose={() => onClose()}>
      <div className="grid2">
        <Field label="名字" hint="审计日志里写的就是它，建好以后不能改。"><Input value={name} disabled={Boolean(current)} autoComplete="off" placeholder="release-pipeline" onChange={(e) => setName(e.target.value)} /></Field>
        <Field label="说明（可选）"><Input value={description} placeholder="用在哪里，出问题找谁" onChange={(e) => setDescription(e.target.value)} /></Field>
      </div>
      <FieldGroup label="角色"><Choices label="角色" value={role} onChange={setRole} options={ROLES.map(([r, text]) => ({ value: r, title: ROLE_LABEL[r], text }))} /></FieldGroup>
      <FieldGroup label="能管哪些项目">
        <Choices label="能管哪些项目" value={scope} onChange={setScope} options={[{ value: 'all', title: '全部项目', text: '包括以后新建的。' }, { value: 'some', title: '指定的项目' }]} />
        {scope === 'some' && <div className="inset">{all.map((p) => <Check key={p.name} checked={projects.includes(p.name)} onChange={(on) => setProjects(on ? [...projects, p.name] : projects.filter((x) => x !== p.name))}>{p.name}</Check>)}</div>}
      </FieldGroup>
      {scope === 'some' && projects.length > 0 && (
        <FieldGroup label="在哪些项目里当项目管理员（可选）">
          <div className="inset">{projects.map((p) => <Check key={p} checked={managed.includes(p)} onChange={(on) => setManaged(on ? [...managed, p] : managed.filter((x) => x !== p))}>{p}</Check>)}</div>
          <p className="hint">可以管那个项目的成员和 API 密钥，适合自动开通、回收权限的脚本。</p>
        </FieldGroup>
      )}
      {current && <Check checked={disabled} onChange={setDisabled}>停用：令牌马上不能用，重新启用后照旧</Check>}
      <ModalFoot><Btn kind="ghost" onClick={() => onClose()}>取消</Btn><Btn kind="primary" need="user.manage" disabled={!name.trim() || !scope || (scope === 'some' && projects.length === 0)} onClick={save}>{current ? '保存' : '创建，下一步建令牌'}</Btn></ModalFoot>
    </Modal>
  )
}

function TokensDialog({ account, onClose }: { account: ServiceAccount; onClose: () => void }) {
  const now = useNow()
  const [days, setDays] = useState<number>(90)
  const [created, setCreated] = useState('')
  const path = { name: account.name }
  const full = account.tokens.filter((t) => expiry(t.expiresAt, now).state !== 'expired').length >= MAX_TOKENS
  const revoke = async (t: ServiceToken) => {
    const dead = expiry(t.expiresAt, now).state === 'expired'
    const ok = dead || (await confirmDialog({ title: '吊销这个令牌？', body: <p>用它的程序马上会收到 401，不能恢复。{t.lastUsedAt ? `它${used(t, now)}。` : '它还没用过。'}</p>, confirm: '吊销', danger: true }))
    if (ok) await act(() => api('delete', '/service-accounts/{name}/tokens/{id}', { path: { ...path, id: t.id } }), dead ? '已移除' : '已吊销')
  }
  const create = () => act(async () => setCreated((await api('post', '/service-accounts/{name}/tokens', { path, body: { days } })).token))
  if (created) {
    return (
      <Modal title="令牌已创建" onClose={onClose}>
        <div className="mt"><Code text={created} /></div>
        <Note status={WARN}>只显示这一次，关闭后无法再看到。请现在存进流水线的机密变量里。</Note>
        <h3 className="subhead">在流水线里用</h3>
        <div className="mt"><Code text={`export YAIHUB_SERVER=${location.origin}\nexport YAIHUB_TOKEN=…    # 上面的令牌，从机密变量里取\nyaihub apply --yes -f deployment.yaml`} /></div>
        <p className="hint">控制面用内部证书时，还要设 <code>YAIHUB_CA_SHA256</code>，值是控制面启动日志里的 ca_sha256。</p>
        <ModalFoot><Btn kind="primary" onClick={onClose}>已保存，关闭</Btn></ModalFoot>
      </Modal>
    )
  }
  return (
    <Modal title={`${account.name} 的令牌`} onClose={onClose}>
      <p className="hint">最多同时用 {MAX_TOKENS} 个。更换时先建新的，换到程序里；等旧的不再有人用，再吊销它。</p>
      {account.tokens.map((t) => {
        const e = expiry(t.expiresAt, now)
        return (
          <div className="item" key={t.id}>
            <span className="min-w-0 flex-1"><b>{dateTime(t.createdAt).slice(0, 10)} 建的</b> <span className="small muted">{e.state === 'expired' ? '已过期' : `${dateTime(t.expiresAt).slice(0, 10)} 到期，${used(t, now)}`}</span></span>
            <Btn small need="user.manage" onClick={() => revoke(t)}>{e.state === 'expired' ? '移除' : '吊销'}</Btn>
          </div>
        )
      })}
      <Field label="新令牌的有效期" hint="到期后程序会收到 401，到期前记得换。"><Select value={days} disabled={full} onChange={(e) => setDays(Number(e.target.value))}>{VALIDITY.map((d) => <option key={d} value={d}>{d === 365 ? '1 年' : `${d} 天`}</option>)}</Select></Field>
      {full && <Note status={WARN}>已经有 {MAX_TOKENS} 个在用，先吊销一个才能建新的。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>关闭</Btn><Btn kind="primary" need="user.manage" disabled={full} onClick={create}>新建令牌</Btn></ModalFoot>
    </Modal>
  )
}
