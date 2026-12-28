// SPDX-License-Identifier: Apache-2.0
import { Download } from 'lucide-react'
import { useState } from 'react'
import { api, download } from '../api/client.ts'
import { useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { UsageRow } from '../api/types.ts'
import { axis, num, percent } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { byTime, totalsBy, type UsageTotal } from '../lib/usage.ts'
import { Btn, Empty, LinkBtn, Load, Meter, PageHead, Panel, Segmented } from '../ui/basic.tsx'
import { Select, Toolbar } from '../ui/form.tsx'
import { LineChart } from '../ui/chart.tsx'
import { act } from '../ui/dialog.tsx'
import { PersonFilter, ProjectFilter, useProjectScope } from '../ui/project.tsx'
import { Metric, Metrics } from '../ui/metric.tsx'

const RANGES = { day: [24, 'hour', '近 24 小时'], week: [24 * 7, 'hour', '近 7 天'], month: [24 * 30, 'day', '近 30 天'] } as const
type Range = keyof typeof RANGES

export function UsagePage() {
  const [range, setRange] = useState<Range>('day')
  const [key, setKey] = useState('')
  const [service, setService] = useState('')
  const [person, setPerson] = useState('')
  const canKeys = useCan('key.read')
  const keys = useQuery(canKeys ? 'api-keys' : null, () => api('get', '/api-keys')).data ?? []
  const services = useServices().data ?? []
  const { project, many } = useProjectScope()
  const params = () => {
    const [hours, step] = RANGES[range]
    return { key: key || undefined, service: service || undefined, user: person || undefined, project: project || undefined, since: new Date(Date.now() - hours * 3600_000).toISOString(), step }
  }
  const query = useQuery(`usage/${range}/${key}/${service}/${person}/${project}`, () => api('get', '/usage', { query: params() }), 60_000)
  return (
    <>
      <PageHead title="用量" sub="由网关按 API 密钥、使用人和服务统计。只记录次数、长度和时间，不保存请求内容。">
        <LinkBtn to="#/requests">查失败和慢的请求</LinkBtn>
        <Btn icon={Download} onClick={() => act(() => download('/usage', { ...params(), format: 'csv' }, 'yaihub-usage.csv'))}>导出 CSV</Btn>
      </PageHead>
      <Toolbar>
        <div><Segmented label="时间范围" value={range} options={(Object.keys(RANGES) as Range[]).map((r) => [r, RANGES[r][2]] as const)} onChange={setRange} /></div>
        <ProjectFilter />
        {canKeys && <Select aria-label="密钥" className="w-auto min-w-36" value={key} onChange={(e) => setKey(e.target.value)}><option value="">全部密钥</option>{keys.map((k) => <option key={k.id} value={k.id}>{k.name}</option>)}</Select>}
        <PersonFilter value={person} onChange={setPerson} seen={(query.data ?? []).map((r) => r.user)} />
        <Select aria-label="服务" className="w-auto min-w-36" value={service} onChange={(e) => setService(e.target.value)}><option value="">全部服务</option>{services.map((s) => <option key={s.name}>{s.name}</option>)}</Select>
      </Toolbar>
      <Load query={query}>{(rows) => (rows.length ? <UsageView rows={rows} step={RANGES[range][1]} projects={many && !project} /> : <Panel><Empty>这段时间没有请求</Empty></Panel>)}</Load>
    </>
  )
}

function UsageView({ rows, step, projects }: { rows: readonly UsageRow[]; step: 'hour' | 'day'; projects: boolean }) {
  const services = totalsBy(rows, 'service')
  const sum = (pick: (t: UsageTotal) => number) => services.reduce((n, t) => n + pick(t), 0)
  const requests = sum((t) => t.requests)
  const images = sum((t) => t.images)
  const unit = step === 'hour' ? '每小时' : '每天'
  return (
    <>
      <Metrics>
        {([['请求', num(requests), '次'], ['输入 token', axis(sum((t) => t.inputTokens)), '个'], ['输出 token', axis(sum((t) => t.outputTokens)), '个'], ...(images ? [['生成图片', num(images), '张'] as const] : []), ['错误率', percent(requests ? sum((t) => t.errors) / requests : 0, 2), '']] as const).map(([label, value, small]) => (
          <Metric key={label} label={label} value={value} unit={small} />
        ))}
      </Metrics>
      <LineChart title="请求数" unit={`次，${unit}`} lines={services.slice(0, 5).map((s) => ({ name: s.name, points: byTime(rows.filter((r) => (r.service ?? '') === s.id), (r) => r.requests) }))} />
      <LineChart title="token" unit={unit} lines={[{ name: '输入', points: byTime(rows, (r) => r.inputTokens) }, { name: '输出', points: byTime(rows, (r) => r.outputTokens) }]} />
      {images > 0 && <LineChart title="生成图片" unit={`张，${unit}`} lines={[{ name: '图片', points: byTime(rows, (r) => r.images ?? 0) }]} />}
      {projects && <Totals title="按项目" items={totalsBy(rows, 'project')} total={requests} />}
      <div className="cols even"><Totals title="按 API 密钥" items={totalsBy(rows, 'key')} total={requests} /><Totals title="按服务" items={services} total={requests} /></div>
    </>
  )
}

function Totals({ title, items, total }: { title: string; items: readonly UsageTotal[]; total: number }) {
  const images = items.some((t) => t.images)
  return (
    <Panel title={title}>
      <div className="data-table">
        <table>
          <thead><tr><th>名称</th><th className="num">请求</th><th>占比</th><th className="num">输入 token</th><th className="num">输出 token</th>{images && <th className="num">图片</th>}<th className="num">错误</th></tr></thead>
          <tbody>{items.map((t) => <tr key={t.id}><td className="strong">{t.name}</td><td className="num">{num(t.requests)}</td><td><Meter value={total ? t.requests / total : 0} width={70} label="请求占比" /></td><td className="num">{num(t.inputTokens)}</td><td className="num">{num(t.outputTokens)}</td>{images && <td className="num">{num(t.images)}</td>}<td className="num">{num(t.errors)}</td></tr>)}</tbody>
        </table>
      </div>
    </Panel>
  )
}
