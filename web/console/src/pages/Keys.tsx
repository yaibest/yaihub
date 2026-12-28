// SPDX-License-Identifier: Apache-2.0
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { ApiKey, EndUsers, KeyPriority } from '../api/types.ts'
import { useNow } from '../lib/clock.ts'
import { dateTime, num } from '../lib/format.ts'
import { useUser } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { Ago, Btn, Code, Load, MenuItem, Note, PageHead, RowMenu } from '../ui/basic.tsx'
import { Check, Field, Input, Search, Select, Toolbar, useSearch } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { ProjectField, ProjectFilter, useDefaultProject, useProjectScope } from '../ui/project.tsx'
import { fromQuotaForm, QuotaFields, QuotaUse, toQuotaForm } from '../ui/quota.tsx'
import { DISABLED, ENABLED, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

/** 没有设置的不写；全都没有时写“不限”。 */
export const keyLimits = (k: Pick<ApiKey, 'rpm' | 'tpm' | 'ipm' | 'maxInflight' | 'maxSessions'>): string =>
  [k.rpm && `${num(k.rpm)} 请求/分钟`, k.tpm && `${num(k.tpm)} token/分钟`, k.ipm && `${num(k.ipm)} 张图片/分钟`, k.maxInflight && `在途 ${num(k.maxInflight)}`, k.maxSessions && `会话 ${num(k.maxSessions)}`].filter(Boolean).join('，') || '不限'

/** 限额一列：每分钟的上限，和一天或一个月的额度用了多少。 */
export function KeyLimits({ of: k }: { of: ApiKey }) {
  const text = keyLimits(k)
  return <>{(text !== '不限' || !k.quotaUsed) && <div>{text}</div>}{k.priority && k.priority !== 'normal' && <div>请求优先级{PRIORITY[k.priority]}</div>}<QuotaUse quota={k.quota} used={k.quotaUsed} label={`密钥 ${k.name} `} /></>
}

export const PRIORITY: Record<KeyPriority, string> = { high: '高', normal: '普通', low: '低' }

export function KeyStatus({ of: k, now }: { of: ApiKey; now: number }) {
  if (k.revoked) return <Status info={{ ...DISABLED, text: '已吊销' }} />
  if (k.expiresAt && Date.parse(k.expiresAt) < now) return <Status info={{ ...WARN, text: '已过期' }} />
  if (k.paused) return <><Status info={{ ...WARN, text: '已暂停' }} /><div className="small muted wrap">{k.paused}</div></>
  return <Status info={ENABLED} />
}

/** many 为真时要写明只限本项目。 */
export const servicesText = (k: ApiKey, many: boolean): string => (k.services?.length ? k.services.join('、') : many ? '本项目的全部服务' : '全部服务')

const END_USERS: Record<EndUsers, string> = { off: '不统计', plain: '统计，原样记下', hash: '统计，只记哈希' }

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
      <PageHead title="API 密钥" sub={<>调用方用 <code>Authorization: Bearer 密钥</code> 访问服务。应用密钥在这里建，不跟着人失效；个人密钥由本人在“我的密钥”里建，人走了就停。</>}>
        <Btn kind="primary" icon={Plus} need="key.write" onClick={() => setEditing('new')}>新建密钥</Btn>
      </PageHead>
      <Toolbar><Search label="搜索名称、归属人、个人或应用" /><ProjectFilter /></Toolbar>
      <Load query={query}>
        {(items) => (
          <ListTable items={filter(items).filter((k) => match(k.name, k.owner, k.project, k.prefix, k.person ? '个人密钥' : '应用密钥'))} unit="个密钥" empty={items.length ? '没有符合条件的密钥' : '还没有 API 密钥'} head={<tr><th>名称</th>{many && <th>项目</th>}<th>密钥</th><th>状态</th><th>可访问的服务</th><th>限额</th><th>归属人</th><th>有效期</th><th>最近使用</th><th className="num">今日请求</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(k) => (
              <tr key={k.id}>
                <td className="strong nowrap">{k.name}{k.person && <span className="tag ml-1.5">个人</span>}</td>
                {many && <td className="small">{k.project}</td>}
                <td className="mono small nowrap">{k.prefix}…</td>
                <td><KeyStatus of={k} now={now} /></td>
                <td className="small">{servicesText(k, many)}</td>
                <td className="wrap"><KeyLimits of={k} /></td>
                <td className="small">{k.owner || <span className="muted">未指定</span>}</td>
                <td className="small muted nowrap">{k.expiresAt ? dateTime(k.expiresAt).slice(0, 10) : '长期'}</td>
                <td className="small nowrap">{k.lastUsedAt ? <Ago at={k.lastUsedAt} /> : <span className="muted">从未使用</span>}</td>
                <td className="num">{num(k.requestsToday ?? 0)}</td>
                <td className="actions">{!k.revoked && <RowMenu name={k.name}><MenuItem need="key.write" project={k.project} onClick={() => setEditing(k)}>编辑</MenuItem><MenuItem danger need="key.write" project={k.project} onClick={() => revoke(k)}>吊销</MenuItem></RowMenu>}</td>
              </tr>
            )}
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
  const personal = Boolean(current?.person) // 只能收紧，不能换人、不能变成长期
  const [name, setName] = useState(current?.name ?? '')
  const [owner, setOwner] = useState(current?.owner ?? user.name)
  const [day, setDay] = useState(toDay(current?.expiresAt))
  const [limits, setLimits] = useState({ rpm: String(current?.rpm ?? 0), tpm: String(current?.tpm ?? 0), ipm: String(current?.ipm ?? 0), maxInflight: String(current?.maxInflight ?? 0), maxSessions: String(current?.maxSessions ?? 0) })
  const [quota, setQuota] = useState(() => toQuotaForm(current?.quota))
  const levels = (Object.keys(PRIORITY) as KeyPriority[]).filter((v) => v !== 'high' || user.role === 'admin' || current?.priority === 'high')
  const [priority, setPriority] = useState<KeyPriority>(current?.priority ?? 'normal')
  const [endUsers, setEndUsers] = useState<EndUsers>(current?.endUsers ?? 'off')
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
      quota: fromQuotaForm(quota),
      endUsers,
      priority,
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
      {!current && <p className="hint">这是给应用用的密钥，不会因为有人离开而停。自己用的，到<a href={href('my-keys')}>我的密钥</a>里建。</p>}
      <div className="grid2">
        <Field label="名称"><Input value={name} onChange={(e) => setName(e.target.value)} placeholder="客服系统" /></Field>
        <Field label="归属人" hint={personal ? '个人密钥只归本人，不能改。' : undefined}><Input disabled={personal} value={owner} onChange={(e) => setOwner(e.target.value)} /></Field>
        <Field label={personal ? '有效期至（最长 1 年）' : '有效期至（留空为长期）'}><Input type="date" value={day} onChange={(e) => setDay(e.target.value)} /></Field>
        <ProjectField value={project} onChange={(next) => { setProject(next); setChosen([]) }} fixed={Boolean(current)} hint={personal ? '个人密钥不能换项目。' : undefined} need="key.write" />
      </div>
      <h3 className="subhead">限额（0 为不限）</h3>
      <div className="grid2">
        {limit('每分钟请求数', 'rpm')}
        {limit('每分钟 token 数', 'tpm')}
        {limit('每分钟图片张数', 'ipm')}
        {limit('在途请求数', 'maxInflight')}
        {limit('实时会话数', 'maxSessions')}
      </div>
      <Field label="请求优先级" className="mt" hint={`副本都满了、请求要排队时，按 8 : 4 : 1 处理。批量任务用低，在线业务用普通。${levels.includes('high') ? '' : '“高”要管理员来设。'}`}>
        <Select value={priority} onChange={(e) => setPriority(e.target.value as KeyPriority)}>{levels.map((v) => <option key={v} value={v}>{PRIORITY[v]}</option>)}</Select>
      </Field>
      <h3 className="subhead">额度（一天或一个月一共能用多少，0 为不限）</h3>
      <QuotaFields form={quota} onChange={setQuota} />
      <Check checked={some} onChange={setSome}>只允许访问指定的服务</Check>
      {some && <div className="inset">{names.map((n) => <Check key={n} checked={chosen.includes(n)} onChange={(on) => setChosen(on ? [...chosen, n] : chosen.filter((x) => x !== n))}>{n}</Check>)}{names.length === 0 && '还没有服务'}</div>}
      <Field label="统计最终用户" className="mt" hint={<EndUserHint of={endUsers} was={current?.endUsers} />}>
        <Select value={endUsers} onChange={(e) => setEndUsers(e.target.value as EndUsers)}>{(Object.keys(END_USERS) as EndUsers[]).map((v) => <option key={v} value={v}>{END_USERS[v]}</option>)}</Select>
      </Field>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="key.write" project={project} disabled={!name.trim() || (personal && !day) || (some && chosen.length === 0)} onClick={save}>{current ? '保存' : '创建'}</Btn></ModalFoot>
    </Modal>
  )
}

/** 最终用户从哪里取、怎么存。换了设置，以前记下的不变。 */
function EndUserHint({ of, was = 'off' }: { of: EndUsers; was?: EndUsers }) {
  if (of === 'off') return <>应用后面有很多人在用时，可以按人看用量。{was === 'plain' && '以前记下的还在，满 90 天才删。'}</>
  return (
    <>
      按请求头 <code>X-Yaihub-End-User</code>，或请求体的 <code>safety_identifier</code>、<code>user</code> 分开统计，每天最多 1 万个。
      {of === 'plain' ? '标识是手机号、邮箱时，请选“只记哈希”。' : '查的时候填原来的标识就行。'}
      {of === 'hash' && was === 'plain' && '以前原样记下的还在，满 90 天才删。'}
    </>
  )
}
