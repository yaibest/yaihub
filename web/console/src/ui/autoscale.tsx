// SPDX-License-Identifier: Apache-2.0
// 自动扩缩：表单、扩缩对话框，和“现在怎么样、最近为什么加减”。
import { Plus, X } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useQuery } from '../api/query.ts'
import type { Deployment } from '../api/types.ts'
import { AUTOSCALE_OFF, autoscaleForm, autoscaleInput, autoscaleProblem, NO_AUTOSCALE, scheduleText, WHEN, type AutoscaleForm, type ScheduleForm, type When } from '../lib/autoscale.ts'
import { dateTime, duration, num, percent } from '../lib/format.ts'
import { layoutText } from '../lib/layout.ts'
import { Ago, Btn, Empty, Load, Note, Segmented } from './basic.tsx'
import { act, confirmDialog, Modal, ModalFoot, withDowntime } from './dialog.tsx'
import { Field, FieldGroup, Input, Select } from './form.tsx'
import { Metric, Metrics } from './metric.tsx'
import { WARN } from './status.tsx'

export const AUTOSCALE_MODES = [['fixed', '固定个数'], ['auto', '自动']] as const

/** 副本数旁边的“自动，1–6”。 */
export const autoscaleText = (a: { min: number; max: number }): string => `自动，${a.min}–${a.max}`

/** 新副本多久才能用。 */
const startup = (seconds?: number) => (seconds ? `约 ${duration(seconds < 60 ? seconds : Math.round(seconds / 60) * 60)}` : '几分钟，大模型更久')

export function AutoscaleFields({ value: f, onChange, maxInflight, coldStart }: {
  value: AutoscaleForm
  onChange: (next: AutoscaleForm) => void
  maxInflight?: number
  coldStart?: number
}) {
  const set = (patch: Partial<AutoscaleForm>) => onChange({ ...f, ...patch })
  const setRow = (i: number, patch: Partial<ScheduleForm>) => set({ schedules: f.schedules.map((s, j) => (i === j ? { ...s, ...patch } : s)) })
  const each = (Number(f.perReplica) || maxInflight || 0) * ((Number(f.target) || 70) / 100)
  return (
    <>
      <p className="hint">看正在处理和正在排队的请求数：不够用就加，连续 15 分钟用不完才减 1 个，减的时候等手上的请求做完。只加到现在放得下的个数，不去排队等卡。</p>
      <div className="grid2">
        <Field label="最少几个副本"><Input type="number" min={1} value={f.min} onChange={(e) => set({ min: e.target.value })} /></Field>
        <Field label="最多几个副本"><Input type="number" min={1} value={f.max} onChange={(e) => set({ max: e.target.value })} /></Field>
        <Field label="每个副本适合同时处理几个请求" hint={maxInflight ? '不填就用过载保护的上限。' : '不填就用压测得出的安全并发。没有压测过就要填，可以参考推荐配置里估算的并发。'}>
          <Input type="number" min={1} value={f.perReplica} placeholder={maxInflight ? String(maxInflight) : '按压测结果'} onChange={(e) => set({ perReplica: e.target.value })} />
        </Field>
        <Field label="平时用到几成（%）" hint={each ? `平均每个副本超过 ${num(each, 1)} 个请求就加。` : '留一些余地，给新副本启动的那几分钟用。'}>
          <Input type="number" min={1} max={100} value={f.target} onChange={(e) => set({ target: e.target.value })} />
        </Field>
      </div>
      <FieldGroup label="到点调整最少几个（可选）">
        {f.schedules.map((s, i) => (
          <div className="flex flex-wrap items-center gap-2 border-b py-2" key={i} role="group" aria-label={`时间表第 ${i + 1} 条`}>
            <Select aria-label="哪几天" className="w-32" value={s.when} onChange={(e) => setRow(i, { when: e.target.value as When })}>
              {(Object.keys(WHEN) as When[]).map((k) => <option key={k} value={k}>{WHEN[k]}</option>)}
            </Select>
            {s.when === 'cron'
              ? <Input aria-label="分 时 日 月 星期" className="w-40 font-mono" value={s.cron} placeholder="0 8 1 * *" onChange={(e) => setRow(i, { cron: e.target.value })} />
              : <Input aria-label="几点" type="time" className="w-28" value={s.time} onChange={(e) => setRow(i, { time: e.target.value })} />}
            <span className="small nowrap">起最少</span>
            <Input aria-label="最少几个" type="number" min={1} className="w-20" value={s.min} onChange={(e) => setRow(i, { min: e.target.value })} />
            <span className="small">个</span>
            <span className="space" />
            <Btn small kind="ghost danger" icon={X} aria-label={`删除时间表第 ${i + 1} 条`} onClick={() => set({ schedules: f.schedules.filter((_, j) => j !== i) })}>删除</Btn>
          </div>
        ))}
        <div className="mt-2"><Btn small icon={Plus} onClick={() => set({ schedules: [...f.schedules, { when: 'workdays', time: '08:00', cron: '', min: f.max || f.min }] })}>加一条</Btn></div>
        <p className="hint">一直用到下一条到点，按系统设置里的时区。规律的高峰提前加最可靠：新副本要{startup(coldStart)}才能用。</p>
      </FieldGroup>
    </>
  )
}

/** 改副本数，或者交给平台自动增减。 */
export function ScaleDialog({ d, onClose }: { d: Deployment; onClose: () => void }) {
  const [form, setForm] = useState(() => (d.autoscale ? autoscaleForm(d.autoscale) : { ...NO_AUTOSCALE, min: String(Math.max(1, d.replicas)) }))
  const [count, setCount] = useState(String(d.replicas))
  const value = Number(count)
  const changed = form.on ? JSON.stringify(form) !== JSON.stringify(autoscaleForm(d.autoscale)) : Boolean(d.autoscale) || value !== d.replicas
  const problem = form.on ? autoscaleProblem(form) : count !== '' && Number.isInteger(value) && value >= 0 ? undefined : '副本数应是 0 以上的整数。'
  const put = (body: { autoscale: typeof AUTOSCALE_OFF; replicas?: number }) =>
    withDowntime((allowDowntime) => api('put', '/deployments/{name}', { path: { name: d.name }, body: { name: d.name, version: d.version, spec: d.spec, allowDowntime: allowDowntime ?? d.allowDowntime, ...body } }))
  const save = async () => {
    if (form.on) {
      if (await act(() => put({ autoscale: autoscaleInput(form) }), '已保存，几秒内生效')) onClose()
      return
    }
    if (value === 0) {
      const ok = await confirmDialog({ title: '停止全部副本？', body: <p>副本数为 0 时，这个部署不再处理请求。</p>, confirm: '停止', danger: true })
      if (!ok) return
    }
    const done = await act(
      () => d.autoscale
        ? put({ autoscale: AUTOSCALE_OFF, replicas: value })
        : withDowntime((allowDowntime) => api('post', '/deployments/{name}/actions', { path: { name: d.name }, body: { action: 'scale', replicas: value, allowDowntime } })),
      `${d.autoscale ? '已关掉自动扩缩，' : ''}副本数已改为 ${value}`,
    )
    if (done) onClose()
  }
  const each = d.spec.resources?.memoryBudget ? `每个副本和其他副本共享一张卡，显存预算 ${d.spec.resources.memoryBudget}` : `每个副本占 ${layoutText(d.spec.resources)}`
  return (
    <Modal title={`扩缩 ${d.name}`} onClose={onClose}>
      <Segmented label="怎么定副本数" value={form.on ? 'auto' : 'fixed'} options={AUTOSCALE_MODES} onChange={(m) => setForm({ ...form, on: m === 'auto' })} />
      {form.on
        ? <AutoscaleFields value={form} onChange={setForm} maxInflight={d.maxInflight} coldStart={d.coldStartSeconds} />
        : <Field label="副本数" hint={`${each}。扩缩不产生新修订，减少副本时先排空再停止。`}><Input type="number" min={0} value={count} onChange={(e) => setCount(e.target.value)} /></Field>}
      {problem && changed && <p className="hint" role="status">{problem}</p>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" disabled={Boolean(problem) || !changed} onClick={save}>保存</Btn></ModalFoot>
    </Modal>
  )
}

const BASIS: Record<string, string> = { perReplica: '设定的值', maxInflight: '过载保护的上限', profile: '压测得出的安全并发' }
const REASONS = ['AutoScaled', 'AutoScaleShort']

/** 点开“自动，1–6”看到的：现在的负载、需要几个、最近的加减和原因。 */
export function AutoscaleDialog({ d, onEdit, onClose }: { d: Deployment; onEdit: () => void; onClose: () => void }) {
  const events = useQuery(`autoscale/${d.name}`, () => api('get', '/events', { query: { object: `deployment/${d.name}`, limit: 500 } }))
  const a = d.autoscale
  const now = d.autoscaling
  return (
    <Modal title={`自动扩缩 ${d.name}`} onClose={onClose}>
      {now ? (
        <Metrics>
          <Metric label="副本" value={d.replicas} foot={`最少 ${now.min}，最多 ${a?.max ?? '—'}`} />
          <Metric label="需要" value={now.perReplica ? now.needed : '—'} foot={now.perReplica ? '按最近 1 分钟' : '还算不出来'} />
          <Metric label="正在处理" value={num(now.inflight, 1)} foot="最近 1 分钟平均" />
          <Metric label="正在排队" value={num(now.queued, 1)} foot="最近 1 分钟平均" />
        </Metrics>
      ) : <Note>还没有负载数据，过半分钟再看。</Note>}
      {now?.short && <Note status={WARN}>{now.short}</Note>}
      {now?.paused && <Note>{now.paused}</Note>}
      {now?.note && <Note>{now.note}</Note>}
      {now?.perReplica ? <p className="hint">平均每个副本处理 {num(now.perReplica, 1)} 个请求：{BASIS[now.basis ?? ''] ?? now.basis}的 {percent(a?.target || 0.7)}。新副本要{startup(d.coldStartSeconds)}才能用。</p> : null}
      {a?.schedules?.length ? (
        <>
          <h3 className="subhead">时间表</h3>
          <ul>{a.schedules.map((s) => <li key={`${s.cron}/${s.min}`} className="small">{scheduleText(s)}</li>)}</ul>
          {now?.nextAt && <p className="hint">下一次：{dateTime(now.nextAt)}，最少 {now.nextMin} 个。</p>}
        </>
      ) : null}
      <h3 className="subhead">最近的加减</h3>
      <Load query={events}>
        {(all) => {
          const list = all.filter((e) => e.object === `deployment/${d.name}` && REASONS.includes(e.reason)).slice(0, 20)
          return list.length === 0 ? <Empty>还没有加减过</Empty> : (
            <div className="max-h-72 overflow-y-auto">{list.map((e) => <div className="small flex items-baseline gap-4 border-b py-2" key={e.id}><span className="muted nowrap w-18 shrink-0"><Ago at={e.time} /></span><span className="min-w-0 flex-1">{e.message}</span></div>)}</div>
          )
        }}
      </Load>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>关闭</Btn><Btn kind="primary" need="deployment.write" onClick={onEdit}>修改</Btn></ModalFoot>
    </Modal>
  )
}
