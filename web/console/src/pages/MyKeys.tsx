// SPDX-License-Identifier: Apache-2.0
// 我的密钥：自己建、续期、吊销个人密钥，看能调用哪些服务，复制能直接跑的代码。使用者登录后的首页。
import { ExternalLink, Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useCurrency, useProjects, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { ApiKey, MyQuota, Service } from '../api/types.ts'
import { useNow } from '../lib/clock.ts'
import { expiry, VALIDITY } from '../lib/expiry.ts'
import { axis, kindLabel, money, num } from '../lib/format.ts'
import { useUser } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { curlFor, pythonFor, useGatewayUrl, withKey } from '../lib/snippets.ts'
import { sumUsage } from '../lib/usage.ts'
import { Ago, Btn, Callout, Code, Empty, LinkBtn, Load, MenuItem, Note, PageHead, Panel, RowMenu, Segmented } from '../ui/basic.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { OUTSIDE, OutsideNote } from '../ui/external.tsx'
import { Check, Choices, Field, Input, Select } from '../ui/form.tsx'
import { Metric, Metrics } from '../ui/metric.tsx'
import { useDefaultProject } from '../ui/project.tsx'
import { fromQuotaForm, QuotaFields, QuotaUse, toQuotaForm } from '../ui/quota.tsx'
import { SERVICE_STATUS, Status, WARN } from '../ui/status.tsx'
import { KeyLimits, KeyStatus, servicesText } from './Keys.tsx'

/** 到期前几天开始提醒。 */
const SOON = 7
/** 每人在每个项目里最多几把没过期的。 */
const MAX_KEYS = 5
const DEFAULT_DAYS = 90

const useMyKeys = () => useQuery('my-keys', () => api('get', '/me/api-keys'))
const renew = (k: ApiKey, days: number) =>
  act(() => api('post', '/me/api-keys/{id}/renew', { path: { id: k.id }, body: { days } }), `${k.name} 已续期 ${days} 天，密钥不变`)
const alive = (k: ApiKey, now: number) => expiry(k.expiresAt ?? '', now, SOON).state !== 'expired'

/** 快到期的提醒，点一下就续期。没有快到期的就什么都不显示。 */
export function ExpiringKeys() {
  const keys = useMyKeys().data ?? []
  const now = useNow()
  const soon = keys.filter((k) => expiry(k.expiresAt ?? '', now, SOON).state === 'soon')
  if (soon.length === 0) return null
  return (
    <Callout tone="warn" title={`你有 ${soon.length} 把个人密钥快到期了`}>
      {soon.map((k) => (
        <div className="item" key={k.id}>
          <span className="min-w-0 flex-1"><b>{k.name}</b> <span className="small muted">{expiry(k.expiresAt ?? '', now, SOON).text}，到期后用它的程序会收到 401</span></span>
          <Btn small onClick={() => renew(k, DEFAULT_DAYS)}>续期 {DEFAULT_DAYS} 天</Btn>
        </div>
      ))}
    </Callout>
  )
}

export function MyKeysPage() {
  const user = useUser()
  const now = useNow()
  const keys = useMyKeys()
  const services = useServices()
  const projects = useProjects().data ?? []
  const open = projects.filter((p) => p.selfService)
  const [creating, setCreating] = useState(false)
  const [renewing, setRenewing] = useState<ApiKey>()
  const [limiting, setLimiting] = useState<ApiKey>()
  const many = projects.length > 1
  const closed = projects.length > 0 && open.length === 0
  const revoke = async (k: ApiKey) => {
    const ok = !alive(k, now) || (await confirmDialog({
      title: `吊销密钥 ${k.name}？`,
      body: <p>用它的程序会立刻收到 401，不能恢复。{k.requestsToday ? `今天它已经发了 ${num(k.requestsToday)} 个请求。` : ''}</p>,
      confirm: '吊销',
      danger: true,
    }))
    if (ok) await act(() => api('delete', '/me/api-keys/{id}', { path: { id: k.id } }), '已吊销')
  }
  const create = <Btn kind="primary" icon={Plus} disabled={open.length === 0} title={closed ? '你的项目都关掉了密钥自助，请找项目管理员要一把' : undefined} onClick={() => setCreating(true)}>新建密钥</Btn>
  return (
    <>
      <PageHead title="我的密钥" sub="在自己的程序里调用模型用。它跟着你的账号走：账号停用、离开项目以后就不能用。线上应用请找项目管理员建应用密钥。">{create}</PageHead>
      <ExpiringKeys />
      <Load query={keys}>
        {(items) => items.length === 0 ? (
          <Panel><Empty>{closed ? '你的项目没有打开密钥自助。请找项目管理员要一把密钥。' : '还没有密钥。建一把，就能照下面的代码调用模型。'}</Empty></Panel>
        ) : (
          <Panel flush>
            <div className="data-table">
              <table>
                <thead><tr><th>名称</th>{many && <th>项目</th>}<th>密钥</th><th>状态</th><th>可访问的服务</th><th>限额</th><th>有效期</th><th>最近使用</th><th className="num">今日请求</th><th className="actions"><span className="sr-only">操作</span></th></tr></thead>
                <tbody>
                  {items.map((k) => {
                    const until = expiry(k.expiresAt ?? '', now, SOON)
                    return (
                      <tr key={k.id}>
                        <td className="strong nowrap">{k.name}</td>
                        {many && <td className="small">{k.project}</td>}
                        <td className="mono small nowrap">{k.prefix}…</td>
                        <td><KeyStatus of={k} now={now} /></td>
                        <td className="small">{servicesText(k, many)}</td>
                        <td className="wrap"><KeyLimits of={k} /></td>
                        <td className="small nowrap">{until.state === 'soon' ? <Status info={{ ...WARN, text: until.text }} /> : until.text}</td>
                        <td className="small nowrap">{k.lastUsedAt ? <Ago at={k.lastUsedAt} /> : <span className="muted">从未使用</span>}</td>
                        <td className="num">{num(k.requestsToday ?? 0)}</td>
                        <td className="actions"><RowMenu name={k.name}><MenuItem onClick={() => setRenewing(k)}>续期</MenuItem><MenuItem onClick={() => setLimiting(k)}>改额度</MenuItem><MenuItem danger onClick={() => revoke(k)}>吊销</MenuItem></RowMenu></td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          </Panel>
        )}
      </Load>
      <Left />
      <Used person={user.name} />
      <Load query={services}>{(items) => <Callable services={items} />}</Load>
      {creating && <CreateKey keys={keys.data ?? []} services={services.data ?? []} onClose={() => setCreating(false)} />}
      {limiting && <LimitKey of={limiting} onClose={() => setLimiting(undefined)} />}
      {renewing && <RenewKey of={renewing} onClose={() => setRenewing(undefined)} />}
    </>
  )
}

const LAYER: Record<MyQuota['layer'], (q: MyQuota) => [string, string]> = {
  person: (q) => [`我在 ${q.project} 里`, '体验页和个人密钥合在一起算'],
  project: (q) => [`整个 ${q.project} 项目`, '大家合用'],
  key: (q) => [`密钥 ${q.keyName}`, '只管这一把'],
}

/** 剩余额度。先用完的那一个先停，所以都列出来。没有设额度就不显示。 */
function Left() {
  const items = useQuery('my-quotas', () => api('get', '/me/usage'), 10_000).data ?? []
  if (items.length === 0) return null
  return (
    <Panel title="我的额度" note="哪一个先用完，就停在哪一个，到时间自动恢复。急用时，密钥的自己改，别的找项目管理员。">
      {items.map((q) => {
        const [title, note] = LAYER[q.layer](q)
        return <div className="item" key={`${q.layer}/${q.project}/${q.key ?? ''}`}><span className="min-w-0 flex-1"><b>{title}</b> <span className="small muted">{note}</span></span><QuotaUse quota={q.quota} used={q.used} label={title} column /></div>
      })}
    </Panel>
  )
}

/** 近 30 天用了多少，体验页的也算。 */
function Used({ person }: { person: string }) {
  const query = useQuery('my-usage', () => api('get', '/usage', { query: { user: person, since: new Date(Date.now() - 30 * 86400_000).toISOString(), groupBy: ['project'], step: 'total' } }), 60_000)
  const currency = useCurrency()
  if (!query.data) return null
  const total = sumUsage(query.data)
  return (
    <Metrics>
      <Metric label="请求" value={axis(total.requests)} unit="次" foot="近 30 天，包括体验页" />
      <Metric label="失败" value={axis(total.errors)} unit="次" foot={<a href={href('requests')}>看原因</a>} />
      <Metric label="输入 token" value={axis(total.inputTokens)} unit="个" foot="近 30 天" />
      <Metric label="输出 token" value={axis(total.outputTokens)} unit="个" foot="近 30 天" />
      {total.cost > 0 && <Metric label="成本" value={money(total.cost)} unit={currency} foot="近 30 天" />}
    </Metrics>
  )
}

function Callable({ services }: { services: readonly Service[] }) {
  const [chosen, setChosen] = useState('')
  const service = pick(services, chosen)
  if (!service) return <Panel title="能调用的服务"><Empty>你的项目里还没有服务</Empty></Panel>
  return (
    <Panel title="能调用的服务" note="选一个，旁边就是调用它的代码。" actions={<LinkBtn small icon={ExternalLink} to={`${href('playground')}?service=${encodeURIComponent(service.name)}`}>先在体验页试试</LinkBtn>}>
      <div className="grid gap-5 lg:grid-cols-[17rem_minmax(0,1fr)]">
        <div className="max-h-56 overflow-y-auto p-0.5 lg:max-h-96">
          <Choices label="服务" value={service.name} onChange={setChosen} options={services.map((s) => ({ value: s.name, title: s.name, text: [kindLabel(s.kind), s.vision && '能看图', s.external && OUTSIDE, s.state !== 'available' && SERVICE_STATUS[s.state].text].filter(Boolean).join('，') }))} />
        </div>
        <CallCode service={service} />
      </div>
    </Panel>
  )
}

const pick = (services: readonly Service[], name: string) => services.find((s) => s.name === name) ?? services.find((s) => s.state === 'available') ?? services[0]

/** 调用一个服务的代码。secret 是刚建好的密钥，直接填进代码里。 */
function CallCode({ service, secret }: { service: Service; secret?: string }) {
  const gateway = useGatewayUrl()
  const [language, setLanguage] = useState<'curl' | 'python'>('curl')
  const code = (language === 'curl' ? curlFor : pythonFor)(gateway, service.name, service.kind, { image: false })
  return (
    <div className="min-w-0">
      <OutsideNote service={service} />
      <Segmented label="语言" value={language} options={[['curl', 'curl'], ['python', 'Python']]} onChange={setLanguage} />
      <div className="mt"><Code text={secret ? withKey(code, secret) : code} /></div>
      <p className="hint">{secret ? '代码里已经填好这把密钥，复制到终端就能跑。' : '把 YAIHUB_KEY 换成你的密钥。'}网关用内部 CA 签发的证书时，要先信任这份 CA。</p>
    </div>
  )
}

function CreateKey({ keys, services, onClose }: { keys: readonly ApiKey[]; services: readonly Service[]; onClose: () => void }) {
  const now = useNow()
  const projects = useProjects().data ?? []
  const open = projects.filter((p) => p.selfService)
  const closed = projects.filter((p) => !p.selfService).map((p) => p.name)
  const fallback = useDefaultProject()
  const [name, setName] = useState('')
  const [picked, setPicked] = useState<string>()
  const project = picked ?? (open.some((p) => p.name === fallback) ? fallback : (open[0]?.name ?? ''))
  const [days, setDays] = useState(DEFAULT_DAYS)
  const [some, setSome] = useState(false)
  const [chosen, setChosen] = useState<string[]>([])
  const [limited, setLimited] = useState(false)
  const [quota, setQuota] = useState(() => toQuotaForm(undefined))
  const [created, setCreated] = useState('')
  const inside = services.filter((s) => !s.project || s.project === project)
  const full = keys.filter((k) => k.project === project && alive(k, now)).length >= MAX_KEYS
  const save = () => act(async () => setCreated((await api('post', '/me/api-keys', { body: { name: name.trim(), project, services: some ? chosen : [], days, quota: limited ? fromQuotaForm(quota) : undefined } })).key))
  if (created) return <Created secret={created} services={some ? inside.filter((s) => chosen.includes(s.name)) : inside} onClose={onClose} />
  return (
    <Modal title="新建密钥" onClose={onClose}>
      <Field label="名称" hint="写用在哪里，以后好认。"><Input value={name} placeholder="我的笔记本" onChange={(e) => setName(e.target.value)} /></Field>
      <div className={projects.length > 1 ? 'grid2' : undefined}>
        {projects.length > 1 && (
          <Field label="项目" hint={closed.length ? `${closed.join('、')} 没有打开密钥自助，要找它的项目管理员要。` : '只能调用这个项目的服务。'}>
            <Select value={project} onChange={(e) => { setPicked(e.target.value); setChosen([]) }}>{open.map((p) => <option key={p.name}>{p.name}</option>)}</Select>
          </Field>
        )}
        <Field label="有效期" hint="到期前 7 天会提醒，点一下就续期，密钥不变。"><Select value={days} onChange={(e) => setDays(Number(e.target.value))}>{VALIDITY.map(([d, text]) => <option key={d} value={d}>{text}</option>)}</Select></Field>
      </div>
      <Check checked={some} onChange={setSome}>只允许访问指定的服务</Check>
      {some && <div className="inset">{inside.map((s) => <Check key={s.name} checked={chosen.includes(s.name)} onChange={(on) => setChosen(on ? [...chosen, s.name] : chosen.filter((x) => x !== s.name))}>{s.name}</Check>)}{inside.length === 0 && '还没有服务'}</div>}
      <Check checked={limited} onChange={setLimited}>给这把密钥定额度 <span className="muted">免得程序写错了，一下子用光</span></Check>
      {limited && <div className="inset"><QuotaFields form={quota} onChange={setQuota} /></div>}
      {full && <Note status={WARN}>你在 {project} 里已经有 {MAX_KEYS} 把密钥，不能再多。请先吊销不用的。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" disabled={!name.trim() || !project || full || (some && chosen.length === 0)} onClick={save}>创建</Btn></ModalFoot>
    </Modal>
  )
}

function Created({ secret, services, onClose }: { secret: string; services: readonly Service[]; onClose: () => void }) {
  const [chosen, setChosen] = useState('')
  const service = pick(services, chosen)
  return (
    <Modal title="密钥已创建" size="lg" onClose={onClose}>
      <div className="mt"><Code text={secret} /></div>
      <Note status={WARN}>只显示这一次，关闭后无法再看到。请现在保存好，丢了就重建一把。</Note>
      {service && (
        <>
          <h3 className="subhead">马上试一下</h3>
          {services.length > 1 && <Field label="服务"><Select value={service.name} onChange={(e) => setChosen(e.target.value)}>{services.map((s) => <option key={s.name} value={s.name}>{s.name}{s.state === 'available' ? '' : `（${SERVICE_STATUS[s.state].text}）`}</option>)}</Select></Field>}
          <div className="mt"><CallCode service={service} secret={secret} /></div>
        </>
      )}
      <ModalFoot><Btn kind="primary" onClick={onClose}>已保存，关闭</Btn></ModalFoot>
    </Modal>
  )
}

function LimitKey({ of: k, onClose }: { of: ApiKey; onClose: () => void }) {
  const [form, setForm] = useState(() => toQuotaForm(k.quota))
  const save = async () => {
    if (await act(() => api('put', '/me/api-keys/{id}/quota', { path: { id: k.id }, body: fromQuotaForm(form) }), '额度已保存，几秒内生效')) onClose()
  }
  return (
    <Modal title={`${k.name} 的额度`} onClose={onClose}>
      <QuotaFields form={form} onChange={setForm} />
      <p className="hint">0 为不限。项目和你自己的额度照样管着它。</p>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" onClick={save}>保存</Btn></ModalFoot>
    </Modal>
  )
}

function RenewKey({ of: k, onClose }: { of: ApiKey; onClose: () => void }) {
  const [days, setDays] = useState(DEFAULT_DAYS)
  const save = async () => {
    if (await renew(k, days)) onClose()
  }
  return (
    <Modal title={`给 ${k.name} 续期`} size="sm" onClose={onClose}>
      <Field label="从今天起多久" hint="密钥不变，用它的程序不用改。"><Select value={days} onChange={(e) => setDays(Number(e.target.value))}>{VALIDITY.map(([d, text]) => <option key={d} value={d}>{text}</option>)}</Select></Field>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" onClick={save}>续期</Btn></ModalFoot>
    </Modal>
  )
}
