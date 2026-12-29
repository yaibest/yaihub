// SPDX-License-Identifier: Apache-2.0
// 设置：事件推送渠道，日志外送。列表加侧边编辑，每次保存只改一项。
import { Plus } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { api } from '../api/client.ts'
import { useProjects, useSecrets } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Channel, ChannelType, DeliveryStatus, Level, LogSink, LogSinkType, Schemas } from '../api/types.ts'
import { num } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { compact, fromLines, toLines } from '../lib/text.ts'
import { Btn, Empty, MenuItem, Note, Panel, RowMenu } from '../ui/basic.tsx'
import { confirmDialog, Drawer, ModalFoot } from '../ui/dialog.tsx'
import { SecretSelect } from '../ui/EnvSettingsForm.tsx'
import { Check, Field, FieldGroup, Input, Select, Textarea } from '../ui/form.tsx'
import { LEVEL_STATUS, OK, Status, WARN } from '../ui/status.tsx'
import { saveSettings, TestButton, type TabProps } from './settingsTab.tsx'

const useDeliveries = () => useQuery('deliveries', () => api('get', '/settings/deliveries'), 10_000).data ?? []

function Delivery({ status }: { status: DeliveryStatus | undefined }) {
  if (!status) return <span className="muted">—</span>
  const { pending, failed = 0, lastError } = status
  return (
    <>
      <Status info={lastError ? { ...WARN, text: '最近一次发送失败' } : { ...OK, text: '正常' }} />
      <div className="small muted">等待发送 {num(pending)} 条{failed > 0 && `，已放弃 ${num(failed)} 条`}{lastError && <p>{lastError}</p>}</div>
    </>
  )
}

const LEVELS = ['info', 'warn', 'serious', 'critical'] as const satisfies readonly Level[]
const CHANNELS: Record<ChannelType, string> = { wecom: '企业微信机器人', dingtalk: '钉钉机器人', feishu: '飞书机器人', email: '邮件', webhook: 'Webhook（JSON）' }
const SINKS: Record<LogSinkType, [string, string]> = { loki: ['Loki', 'https://loki.corp:3100'], otlp: ['OpenTelemetry（OTLP）', 'https://otel.corp:4318'], syslog: ['syslog', 'tls://syslog.corp:6514'] }

export function DeliveryTab({ current, reload }: TabProps) {
  const [base] = useState(current)
  const channels = base.channels ?? []
  const sinks = base.logSinks ?? []
  return (
    <>
      <Items title="推送渠道" note="达到级别的事件会发到这里；发不出去会重试，最多 10 次" target="channel" items={channels}
        empty="还没有推送渠道。出问题时只能在控制台里看到。" head={['类型', '最低级别', '项目']}
        cells={(c) => [CHANNELS[c.type], LEVEL_STATUS[c.minLevel ?? 'warn'].text, c.projects?.length ? c.projects.join('、') : '全部']}
        onSave={(items) => saveSettings(base, { channels: items }, reload)}
        editor={(props) => <ChannelEditor {...props} />} />
      <Items title="日志外送" note="从添加的时刻开始外送；对方恢复后会从断开的地方继续" target="logSink" items={sinks}
        empty="还没有外送目标。事件、审计日志、请求记录只保存在控制面的数据库里。" head={['类型', '地址', '内容']}
        cells={(s) => [SINKS[s.type][0], s.address, [s.events && '事件', s.audit && '审计日志', s.requests && '请求记录'].filter(Boolean).join('、')]}
        onSave={(items) => saveSettings(base, { logSinks: items }, reload)}
        editor={(props) => <SinkEditor {...props} />} />
    </>
  )
}

interface EditorProps<T> {
  /** 没有时是新建。 */
  current?: T
  taken: readonly string[]
  onSave: (item: T) => Promise<boolean>
  onClose: () => void
}

function Items<T extends { name: string }>({ title, note, target, items, empty, head, cells, onSave, editor }: {
  title: string
  note: string
  target: Schemas['SettingTest']['target'] & DeliveryStatus['target']
  items: readonly T[]
  empty: string
  head: readonly string[]
  cells: (item: T) => ReactNode[]
  onSave: (items: T[]) => Promise<boolean>
  editor: (props: EditorProps<T>) => ReactNode
}) {
  const deliveries = useDeliveries()
  const [editing, setEditing] = useState<T | 'new'>()
  const current = editing === 'new' ? undefined : editing
  const remove = async (item: T) => {
    const ok = await confirmDialog({ title: `移除 ${item.name}？`, body: <p>还没发出去的内容不再发送。</p>, confirm: '移除', danger: true })
    if (ok) await onSave(items.filter((x) => x !== item))
  }
  return (
    <Panel title={title} note={note} flush actions={<Btn small icon={Plus} need="settings.write" onClick={() => setEditing('new')}>添加</Btn>}>
      {items.length === 0 ? <Empty>{empty}</Empty> : (
        <div className="data-table [&_td]:h-13">
          <table>
            <thead><tr><th>名字</th>{head.map((h) => <th key={h}>{h}</th>)}<th>状态</th><th><span className="sr-only">操作</span></th></tr></thead>
            <tbody>
              {items.map((item) => (
                <tr key={item.name}>
                  <td className="strong">{item.name}</td>
                  {cells(item).map((cell, i) => <td key={head[i]}>{cell}</td>)}
                  <td><Delivery status={deliveries.find((d) => d.target === target && d.name === item.name)} /></td>
                  <td className="w-16 text-right">
                    <RowMenu name={item.name}>
                      <MenuItem need="settings.write" onClick={() => setEditing(item)}>编辑和测试</MenuItem>
                      <MenuItem danger need="settings.write" onClick={() => remove(item)}>移除</MenuItem>
                    </RowMenu>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {editing && editor({
        current,
        taken: items.filter((x) => x !== current).map((x) => x.name),
        onSave: (item) => onSave(current ? items.map((x) => (x === current ? item : x)) : [...items, item]),
        onClose: () => setEditing(undefined),
      })}
    </Panel>
  )
}

const nameProblem = (name: string, taken: readonly string[]): string | undefined =>
  !name.trim() ? '要有名字。' : taken.includes(name.trim()) ? '已经有这个名字了。' : undefined

function Foot({ problem, onSave, onClose }: { problem?: string; onSave: () => unknown; onClose: () => void }) {
  return (
    <ModalFoot>
      {problem && <span className="mr-auto self-center text-[13px] text-muted-foreground">{problem}</span>}
      <Btn kind="ghost" onClick={onClose}>取消</Btn>
      <Btn kind="primary" need="settings.write" disabled={Boolean(problem)} onClick={onSave}>保存</Btn>
    </ModalFoot>
  )
}

function ChannelEditor({ current, taken, onSave, onClose }: EditorProps<Channel>) {
  const allowed = useCan('settings.write')
  const secrets = useSecrets().data ?? []
  const projects = useProjects().data ?? []
  const [c, setC] = useState<Channel>(current ?? { name: '', type: 'wecom', minLevel: 'warn' })
  const set = (patch: Partial<Channel>) => setC({ ...c, ...patch })
  const mail = c.email ?? { server: '', from: '', to: [] }
  const setMail = (patch: Partial<NonNullable<Channel['email']>>) => set({ email: { ...mail, ...patch } })
  const robot = c.type !== 'webhook' && c.type !== 'email'
  const problem = nameProblem(c.name, taken)
    ?? (c.type === 'webhook' && !/^https?:\/\/\S+$/.test(c.url ?? '') ? '地址要以 http:// 或 https:// 开头。'
      : robot && !c.urlSecret ? '要选一个存放地址的凭据。'
        : c.type === 'email' && !(mail.server && mail.from && mail.to.length) ? '要填服务器、发件人和收件人。' : undefined)
  const secret = (label: string, key: 'urlSecret' | 'signSecret' | 'headerSecret', empty?: string) => (
    <SecretSelect label={label} empty={empty} disabled={!allowed} value={c[key] ?? ''} type={['token', 'opaque']} secrets={secrets} onChange={(value) => set({ [key]: value })} />
  )
  return (
    <Drawer title={current ? `编辑 ${current.name}` : '添加推送渠道'} onClose={onClose}>
      <Field label="名字"><Input disabled={!allowed} value={c.name} placeholder="值班群" onChange={(e) => set({ name: e.target.value })} /></Field>
      <Field label="类型">
        {/* 换类型时去掉只属于旧类型的内容，否则服务端会拒绝 */}
        <Select disabled={!allowed} value={c.type} onChange={(e) => setC({ name: c.name, type: e.target.value as ChannelType, minLevel: c.minLevel, projects: c.projects })}>
          {(Object.keys(CHANNELS) as ChannelType[]).map((t) => <option key={t} value={t}>{CHANNELS[t]}</option>)}
        </Select>
      </Field>
      <Field label="最低级别">
        <Select disabled={!allowed} value={c.minLevel ?? 'warn'} onChange={(e) => set({ minLevel: e.target.value as Level })}>{LEVELS.map((l) => <option key={l} value={l}>{LEVEL_STATUS[l].text}</option>)}</Select>
      </Field>
      {c.type === 'webhook' && (
        <>
          <Field label="地址"><Input disabled={!allowed} value={c.url ?? ''} placeholder="https://" onChange={(e) => set({ url: e.target.value })} /></Field>
          {secret('Authorization 头的凭据', 'headerSecret')}
        </>
      )}
      {robot && (
        <>
          {secret('存放机器人地址的凭据', 'urlSecret', '请选择')}
          <p className="hint">机器人地址里带着密钥，所以要先存成“其他”类型的凭据，再在这里选。</p>
        </>
      )}
      {(c.type === 'dingtalk' || c.type === 'feishu') && secret('加签密钥的凭据（可选）', 'signSecret')}
      {c.type === 'email' && (
        <>
          <Field label="邮件服务器（主机:端口）" hint="465 端口用 TLS，其他端口用 STARTTLS。"><Input disabled={!allowed} value={mail.server} placeholder="smtp.corp:465" onChange={(e) => setMail({ server: e.target.value })} /></Field>
          <Field label="发件人"><Input disabled={!allowed} value={mail.from} placeholder="yaihub@corp.com" onChange={(e) => setMail({ from: e.target.value })} /></Field>
          <Field label="登录用户名（可选）"><Input disabled={!allowed} autoComplete="off" value={mail.username ?? ''} onChange={(e) => setMail({ username: e.target.value })} /></Field>
          <SecretSelect label="登录密码的凭据" disabled={!allowed} value={mail.passwordSecret ?? ''} type={['token', 'opaque']} secrets={secrets} onChange={(passwordSecret) => setMail({ passwordSecret })} />
          <Field label="收件人（每行一个）"><Lines disabled={!allowed} value={mail.to} onChange={(to) => setMail({ to })} /></Field>
        </>
      )}
      {projects.length > 1 && (
        <FieldGroup label="只推送这些项目的事件（不选为全部，包括集群事件）">
          {projects.map((p) => <Check key={p.name} disabled={!allowed} checked={c.projects?.includes(p.name) ?? false} onChange={(on) => set({ projects: on ? [...(c.projects ?? []), p.name] : c.projects?.filter((x) => x !== p.name) })}>{p.name}</Check>)}
        </FieldGroup>
      )}
      {current && <div className="mt pb-6"><TestButton target="channel" name={current.name} dirty={JSON.stringify(c) !== JSON.stringify(current)} label="发一条测试消息" /></div>}
      <Foot problem={problem} onClose={onClose} onSave={() => onSave(compact({ ...c, name: c.name.trim() }))} />
    </Drawer>
  )
}

/** 每行一个的输入框：编辑过程中保留空行，不会边打字边被吃掉。 */
function Lines({ value, onChange, disabled }: { value: readonly string[]; onChange: (lines: string[]) => void; disabled?: boolean }) {
  const [text, setText] = useState(fromLines(value))
  return <Textarea disabled={disabled} value={text} onChange={(e) => { setText(e.target.value); onChange(toLines(e.target.value)) }} />
}

function SinkEditor({ current, taken, onSave, onClose }: EditorProps<LogSink>) {
  const allowed = useCan('settings.write')
  const secrets = useSecrets().data ?? []
  const [s, setS] = useState<LogSink>(current ?? { name: '', type: 'loki', address: '', events: true, audit: true })
  const set = (patch: Partial<LogSink>) => setS({ ...s, ...patch })
  const problem = nameProblem(s.name, taken)
    ?? (!(s.type === 'syslog' ? /^(tls|tcp|udp):\/\/\S+$/ : /^https?:\/\/\S+$/).test(s.address)
      ? (s.type === 'syslog' ? '地址要以 tls://、tcp:// 或 udp:// 开头。' : '地址要以 https:// 或 http:// 开头。')
      : !s.events && !s.audit && !s.requests ? '至少选一种要外送的内容。' : undefined)
  return (
    <Drawer title={current ? `编辑 ${current.name}` : '添加外送目标'} onClose={onClose}>
      <Field label="名字"><Input disabled={!allowed} value={s.name} placeholder="公司日志平台" onChange={(e) => set({ name: e.target.value })} /></Field>
      <Field label="类型"><Select disabled={!allowed} value={s.type} onChange={(e) => set({ type: e.target.value as LogSinkType, tenant: undefined, headerSecret: undefined })}>{(Object.keys(SINKS) as LogSinkType[]).map((t) => <option key={t} value={t}>{SINKS[t][0]}</option>)}</Select></Field>
      <Field label="地址"><Input disabled={!allowed} value={s.address} placeholder={SINKS[s.type][1]} onChange={(e) => set({ address: e.target.value.trim() })} /></Field>
      {/^(http|tcp|udp):/.test(s.address) && <Note status={WARN}>这个地址没有加密，同一网络里的人能看到日志内容。{s.address.startsWith('udp:') && 'UDP 也没有应答，对方忙的时候会丢，平台不知道。'}</Note>}
      {s.type !== 'syslog' && <SecretSelect label="Authorization 头的凭据" disabled={!allowed} value={s.headerSecret ?? ''} type={['token', 'opaque']} secrets={secrets} onChange={(headerSecret) => set({ headerSecret })} />}
      {s.type === 'loki' && <Field label="租户（可选）"><Input disabled={!allowed} value={s.tenant ?? ''} onChange={(e) => set({ tenant: e.target.value })} /></Field>}
      <FieldGroup label="外送的内容">
        <Check disabled={!allowed} checked={s.events ?? false} onChange={(events) => set({ events })}>事件</Check>
        <Check disabled={!allowed} checked={s.audit ?? false} onChange={(audit) => set({ audit })}>审计日志</Check>
        <Check disabled={!allowed} checked={s.requests ?? false} onChange={(requests) => set({ requests })}>请求记录（失败的和慢的请求）</Check>
      </FieldGroup>
      {current && <div className="mt pb-6"><TestButton target="logSink" name={current.name} dirty={JSON.stringify(s) !== JSON.stringify(current)} label="发一条测试日志" /></div>}
      <Foot problem={problem} onClose={onClose} onSave={() => onSave(compact({ ...s, name: s.name.trim() }))} />
    </Drawer>
  )
}
