// SPDX-License-Identifier: Apache-2.0
// 部署详情的“容量”标签：余量、趋势、扩容建议和容量档案。
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useQuery } from '../api/query.ts'
import type { Deployment, DeploymentCapacity, InflightAdvice } from '../api/types.ts'
import { num } from '../lib/format.ts'
import { href } from '../lib/router.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { Ago, Btn, Callout, Empty, Load, Note, Panel } from '../ui/basic.tsx'
import { act } from '../ui/dialog.tsx'
import { Field, Input, Select } from '../ui/form.tsx'
import { LineChart, toPoints } from '../ui/chart.tsx'
import { headroomText } from '../ui/deployments.tsx'
import { ENABLED, Status, WARN } from '../ui/status.tsx'
import { BenchmarkTable, capacityText, sloText, StartBenchmark } from './Benchmarks.tsx'
import { Placement } from './DeploymentForm.tsx'
import { TuningPanel } from './Tuning.tsx'
import { Metric, Metrics } from '../ui/metric.tsx'

const UNITS = { tokens: 'token/秒', requests: '请求/秒' } as const
const LINES: Record<string, string> = { load: '当前负载', capacity: '安全容量' }

export function CapacityTab({ d }: { d: Deployment }) {
  if (d.kind !== 'image') return <Capacity d={d} />
  return (
    <>
      <Panel><Empty>图片生成还不能压测和自动调优，所以没有容量数据。处理得快不快，看“指标”里的请求数和延迟。</Empty></Panel>
      <InflightPanel key={d.maxInflight} d={d} />
    </>
  )
}

/** 过载保护：每个副本同时处理几个请求。建议值来自容量档案，点一下填进来，保存了才生效。 */
function InflightPanel({ d, advice }: { d: Deployment; advice?: InflightAdvice | null }) {
  const [value, setValue] = useState(d.maxInflight ? String(d.maxInflight) : '')
  const next = Math.max(0, Math.floor(Number(value) || 0))
  const save = () => act(
    () => api('put', '/deployments/{name}', { path: { name: d.name }, body: { name: d.name, version: d.version, spec: d.spec, allowDowntime: d.allowDowntime, maxInflight: next } }),
    next ? `每个副本同时处理 ${num(next)} 个请求，几秒内生效` : '已改为不限，几秒内生效',
  )
  const from = advice && <a href={href('bench', advice.benchmarkId)}><Ago at={advice.measuredAt} />的压测</a>
  return (
    <Panel title="过载保护" note="改了不产生新修订，不重启副本">
      <Field label="每个副本同时处理几个请求" hint="超过的在网关排队；排不下，或等得太久，马上告诉调用方现在忙，已经在处理的不会跟着变慢。最多排几个、排多久，在服务里设。">
        <div className="row"><Input type="number" min={0} className="w-36" value={value} placeholder="不限" onChange={(e) => setValue(e.target.value)} /><Btn kind="primary" need="deployment.write" disabled={next === (d.maxInflight ?? 0)} onClick={save}>保存</Btn></div>
      </Field>
      {advice && advice.value > 0 && (
        <div className="row mt"><span className="small">建议 {num(advice.value)} 个：{from}里，超过它就达不到延迟目标。</span>{advice.value !== next && <Btn small need="deployment.write" onClick={() => setValue(String(advice.value))}>填入建议值</Btn>}</div>
      )}
      {advice && advice.value === 0 && <p className="hint">没有建议值。{from}没有压到上限，{advice.message?.replace(/^.*?，/, '')}</p>}
      {!advice && d.kind !== 'image' && <p className="hint">压测一次，就能给出建议值。</p>}
    </Panel>
  )
}

function Capacity({ d }: { d: Deployment }) {
  const [minutes, setMinutes] = useState(1440)
  const [goal, setGoal] = useState('')
  const target = Number(useDebounced(goal)) || undefined
  const query = useQuery(`capacity/${d.name}/${minutes}/${target ?? ''}`, () => api('get', '/deployments/{name}/capacity', { path: { name: d.name }, query: { minutes, target } }), 15_000)
  const runs = useQuery(`benchmarks/${d.name}`, () => api('get', '/benchmarks', { query: { deployment: d.name, limit: 20 } }))
  return (
    <>
      <Load query={query}>
        {(c) => (
          <>
            {!c.profile && (
              <Callout title="还没有容量数据">
                <p>{c.message ?? '这组配置还没有压测过，算不出余量。'}</p>
                <div className="row mt"><StartBenchmark deployment={d.name} /></div>
              </Callout>
            )}
            {c.profile && <Summary c={c} d={d} />}
            <div className="row end">
              <Select aria-label="时间范围" className="w-auto min-w-36" value={minutes} onChange={(e) => setMinutes(Number(e.target.value))}>
                <option value={60}>近 1 小时</option><option value={1440}>近 24 小时</option><option value={10080}>近 7 天</option>
              </Select>
            </div>
            <LineChart title="负载和安全容量" unit={UNITS[c.unit]} lines={c.series.map((s) => ({ name: LINES[s.name] ?? s.name, points: toPoints(s) }))} />
            <Panel title="扩容建议" note="只是预计，没有占用加速卡">
              <Field label={`目标负载（${UNITS[c.unit]}）`} hint="不填时用最近 24 小时的峰值。"><Input type="number" min={0} value={goal} placeholder={c.peakLoad === undefined ? '' : num(c.peakLoad)} onChange={(e) => setGoal(e.target.value)} /></Field>
              {c.advice ? (
                <>
                  <p className="mt"><b>{c.advice.message}</b></p>
                  {c.advice.placements.map((p, i) => <div className="item" key={i}><Placement title={`新副本 ${i + 1}`} placement={p} /><span className="small muted">{p.reasons?.join('；')}</span></div>)}
                  {c.advice.waiting && <Note status={WARN}>{c.advice.waiting}</Note>}
                </>
              ) : <p className="hint">有了容量档案才能给出建议。</p>}
            </Panel>
            <InflightPanel key={d.maxInflight} d={d} advice={c.maxInflight} />
            <Panel title="容量档案" note="绑定在一组具体配置上；配置变了就过期">
              {c.profiles.length === 0 ? <Empty>还没有容量档案</Empty> : (
                <div className="data-table"><table>
                  <thead><tr><th>压测</th><th>配置</th><th>负载和目标</th><th>单副本安全容量</th><th>状态</th></tr></thead>
                  <tbody>{c.profiles.map((p) => (
                    <tr key={p.id}>
                      <td><a href={href('bench', p.benchmarkId)}><Ago at={p.createdAt} /></a></td>
                      <td className="small">{p.engine} · {p.device}<div className="muted mono">{p.args?.join(' ')}</div></td>
                      <td className="small">{p.shape}<div className="muted">{sloText(p.slo)}</div></td>
                      <td>{capacityText(p.capacity, p.type)}</td>
                      <td><Status info={p.expired ? { ...WARN, text: '已过期' } : p.id === c.profile?.id ? { ...ENABLED, text: '正在使用' } : { ...ENABLED, text: '有效' }} />{p.expiredReason && <div className="small muted">{p.expiredReason}</div>}</td>
                    </tr>
                  ))}</tbody>
                </table></div>
              )}
            </Panel>
          </>
        )}
      </Load>
      <Panel title="压测记录" actions={<StartBenchmark deployment={d.name} />}>
        <Load query={runs}>{(items) => (items.length ? <BenchmarkTable items={items} /> : <Empty>还没有压测过</Empty>)}</Load>
      </Panel>
      <TuningPanel d={d} />
    </>
  )
}

function Summary({ c, d }: { c: DeploymentCapacity; d: Deployment }) {
  const unit = UNITS[c.unit]
  return (
    <>
      <Metrics>
        {([
          ['余量', c.headroom === undefined ? '—' : headroomText({ headroom: c.headroom }), c.nearLimitReason ?? '距离安全容量还剩多少'],
          ['当前负载', num(c.load, 1), `${unit}，最近 3 分钟平均`],
          ['安全容量', num(c.capacity, 1), `${unit}，${c.readyReplicas} 个可用副本，每个 ${num(c.perReplica, 1)}`],
          ['预计到达上限', c.daysToLimit === undefined ? '—' : `约 ${num(c.daysToLimit)} 天`, c.daysToLimit === undefined ? '最近 7 天没有明显增长' : '按最近 7 天的趋势'],
        ] as const).map(([label, value, foot]) => (
          <Metric key={label} label={label} value={value} foot={foot} />
        ))}
      </Metrics>
      {c.message && <Note status={WARN}>{c.message}</Note>}
      {d.nearLimit && c.headroom !== undefined && c.headroom >= 20 && <Note>余量还够，但引擎信号显示压力大：{d.nearLimitReason}</Note>}
    </>
  )
}
