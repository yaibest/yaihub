// SPDX-License-Identifier: Apache-2.0
import { Download } from 'lucide-react'
import { useState } from 'react'
import { api, apiPage, download } from '../api/client.ts'
import { useCurrency, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { UsageGroup, UsageRow } from '../api/types.ts'
import { axis, dateTime, money, num, percent } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { externalOf } from '../lib/targets.ts'
import { byService, byTime, sumUsage, usageName, type UsageSum } from '../lib/usage.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { Btn, Empty, LinkBtn, Load, Meter, PageHead, Panel, Segmented } from '../ui/basic.tsx'
import { OutsideTag } from '../ui/external.tsx'
import { Input, Select, Toolbar } from '../ui/form.tsx'
import { LineChart } from '../ui/chart.tsx'
import { act } from '../ui/dialog.tsx'
import { PersonFilter, ProjectFilter, useProjectScope } from '../ui/project.tsx'
import { Metric, Metrics } from '../ui/metric.tsx'

const RANGES = { day: [24, 'hour', '近 24 小时'], week: [24 * 7, 'hour', '近 7 天'], month: [24 * 30, 'day', '近 30 天'] } as const
type Range = keyof typeof RANGES

const GROUPS: Record<UsageGroup, string> = { key: '密钥', service: '服务', project: '项目', user: '使用人', target: '部署', endUser: '最终用户' }
const DETAIL: readonly UsageGroup[] = ['key', 'service', 'project']
/** 表里最多列几行，再多的导出来看。 */
const TOP = 100

export function UsagePage() {
  const [range, setRange] = useState<Range>('day')
  const [key, setKey] = useState('')
  const [service, setService] = useState('')
  const [person, setPerson] = useState('')
  const [picked, setGroup] = useState<UsageGroup>('key')
  const [search, setSearch] = useState('')
  const canKeys = useCan('key.read')
  const canTargets = useCan('platform.read')
  const keys = useQuery(canKeys ? 'api-keys' : null, () => api('get', '/api-keys')).data ?? []
  const services = useServices().data ?? []
  const { project, many } = useProjectScope()

  const shown: Record<UsageGroup, boolean> = { key: true, service: true, project: many && !project, user: canKeys, target: canTargets, endUser: canKeys }
  const groups = (Object.keys(GROUPS) as UsageGroup[]).filter((g) => shown[g])
  const group = shown[picked] ? picked : 'key'
  const typed = useDebounced(search.trim())
  const endUser = group === 'endUser' ? typed : ''

  const [hours, step] = RANGES[range]
  const params = () => ({ key: key || undefined, service: service || undefined, user: person || undefined, project: project || undefined, since: new Date(Date.now() - hours * 3600_000).toISOString() })
  const scope = `${range}/${key}/${service}/${person}/${project}`
  const chart = useQuery(`usage/${scope}`, () => api('get', '/usage', { query: { ...params(), groupBy: ['service'], step } }), 60_000)
  const table = useQuery(`usage-by/${group}/${endUser}/${scope}`, () => apiPage('/usage', { ...params(), groupBy: [group], step: 'total', limit: TOP, endUser: endUser || undefined }), 60_000)
  // 导出的比表里细：密钥、服务、项目和时间都分开
  const save = () => act(() => download('/usage', { ...params(), groupBy: DETAIL.includes(group) || group === 'user' ? DETAIL : [...DETAIL, group], step: group === 'endUser' ? 'day' : step, endUser: endUser || undefined, format: 'csv' }, 'yaihub-usage.csv'))

  return (
    <>
      <PageHead title="用量" sub="由网关统计。只记录次数、长度和时间，不保存请求内容。">
        <LinkBtn to="#/requests">查失败和慢的请求</LinkBtn>
        <Btn icon={Download} onClick={save}>导出 CSV</Btn>
      </PageHead>
      <Toolbar>
        <div><Segmented label="时间范围" value={range} options={(Object.keys(RANGES) as Range[]).map((r) => [r, RANGES[r][2]] as const)} onChange={setRange} /></div>
        <ProjectFilter />
        {canKeys && <Select aria-label="密钥" className="w-auto min-w-36" value={key} onChange={(e) => setKey(e.target.value)}><option value="">全部密钥</option>{keys.map((k) => <option key={k.id} value={k.id}>{k.name}</option>)}</Select>}
        <PersonFilter value={person} onChange={setPerson} seen={(table.data?.items ?? []).map((r) => r.user)} />
        <Select aria-label="服务" className="w-auto min-w-36" value={service} onChange={(e) => setService(e.target.value)}><option value="">全部服务</option>{services.map((s) => <option key={s.name}>{s.name}</option>)}</Select>
      </Toolbar>
      <Load query={chart}>
        {(rows) => {
          if (rows.length === 0) return <Panel><Empty>这段时间没有请求</Empty></Panel>
          const total = sumUsage(rows)
          return (
            <>
              <Overview rows={rows} total={total} unit={step === 'hour' ? '每小时' : '每天'} />
              <Panel title="谁用得多" actions={<Segmented label="按什么看" value={group} options={groups.map((g) => [g, GROUPS[g]] as const)} onChange={setGroup} />}>
                {group === 'endUser' && <Input aria-label="查一个最终用户" placeholder="查一个最终用户：填请求里写的那个标识" className="mb-3 sm:max-w-md" value={search} onChange={(e) => setSearch(e.target.value)} />}
                <Load query={table}>{({ items, total: count }) => <Totals items={items} count={count} by={group} all={total} searching={Boolean(endUser)} />}</Load>
              </Panel>
            </>
          )
        }}
      </Load>
    </>
  )
}

function Overview({ rows, total, unit }: { rows: readonly UsageRow[]; total: UsageSum; unit: string }) {
  const currency = useCurrency()
  return (
    <>
      <Metrics>
        <Metric label="请求" value={num(total.requests)} unit="次" />
        <Metric label="输入 token" value={axis(total.inputTokens)} unit="个" foot={total.cachedTokens ? `缓存命中 ${percent(total.cachedTokens / total.inputTokens)}` : undefined} />
        <Metric label="输出 token" value={axis(total.outputTokens)} unit="个" foot={total.reasoningTokens ? `推理占 ${percent(total.reasoningTokens / total.outputTokens)}` : undefined} />
        {total.images > 0 && <Metric label="生成图片" value={num(total.images)} unit="张" />}
        {total.cost > 0 && <Metric label="成本" value={money(total.cost)} unit={currency} foot="按请求当时的单价" />}
        <Metric label="错误率" value={percent(total.requests ? total.errors / total.requests : 0, 2)} foot={total.rejected ? `被拒绝 ${num(total.rejected)} 次，不算在里面` : undefined} />
      </Metrics>
      <LineChart title="请求数" unit={`次，${unit}`} lines={byService(rows).slice(0, 5).map((s) => ({ name: s.name, points: byTime(s.rows, (r) => r.requests) }))} />
      <LineChart title="token" unit={unit} lines={[{ name: '输入', points: byTime(rows, (r) => r.inputTokens) }, { name: '输出', points: byTime(rows, (r) => r.outputTokens) }]} />
      {total.images > 0 && <LineChart title="生成图片" unit={`张，${unit}`} lines={[{ name: '图片', points: byTime(rows, (r) => r.images ?? 0) }]} />}
      {total.cost > 0 && <LineChart title="成本" unit={`${currency}，${unit}`} lines={byService(rows.filter((r) => r.cost)).slice(0, 5).map((s) => ({ name: s.name, points: byTime(s.rows, (r) => r.cost ?? 0) }))} />}
    </>
  )
}

/** 一段时间里各用了多少，用得多的在前面。all 是这段时间一共用了多少，用来算占比。 */
function Totals({ items, count, by, all, searching }: { items: readonly UsageRow[]; count: number; by: UsageGroup; all: UsageSum; searching: boolean }) {
  const currency = useCurrency()
  const external = new Set((useServices().data ?? []).filter((s) => s.external).map((s) => s.name))
  const outside = (r: UsageRow) => (by === 'target' ? externalOf(r.target) !== undefined : by === 'service' && external.has(r.service ?? ''))
  const first = items[0]
  if (!first) {
    if (by !== 'endUser') return <Empty>这段时间没有请求</Empty>
    return <Empty>{searching ? '这段时间没有这个最终用户的请求' : <>还没有记录。先在<a href={href('keys')}>API 密钥</a>里编辑一把密钥，打开“统计最终用户”。</>}</Empty>
  }
  const has = (column: 'cachedTokens' | 'reasoningTokens' | 'images' | 'cost' | 'rejected') => items.some((r) => r[column])
  const [cached, reasoning, images, cost, rejected] = [has('cachedTokens'), has('reasoningTokens'), has('images'), has('cost'), has('rejected')]
  const tokens = all.inputTokens + all.outputTokens
  const share = (r: UsageRow) => (tokens ? (r.inputTokens + r.outputTokens) / tokens : r.requests / Math.max(1, all.requests))
  const shares = by !== 'endUser' // 最终用户按整天记，和上面的总数对不上
  return (
    <>
      {(count > items.length || by === 'endUser') && (
        <p className="hint mb-3 mt-0">
          {by === 'endUser' && `最终用户按天记，这里从 ${dateTime(first.time).slice(0, 10)} 零点算起。`}
          {count > items.length && `一共 ${num(count)} 个，只列用得最多的 ${items.length} 个。全部的请导出 CSV。`}
        </p>
      )}
      <div className="data-table">
        <table>
          <thead><tr><th>{GROUPS[by]}</th><th className="num">请求</th>{shares && <th>{tokens ? 'token 占比' : '请求占比'}</th>}<th className="num">输入 token</th>{cached && <th className="num">缓存命中</th>}<th className="num">输出 token</th>{reasoning && <th className="num">其中推理</th>}{images && <th className="num">图片</th>}{cost && <th className="num">成本（{currency}）</th>}<th className="num">错误</th>{rejected && <th className="num">被拒绝</th>}</tr></thead>
          <tbody>
            {items.map((r) => {
              const name = usageName(r, by)
              return (
                <tr key={`${r.key}/${r.user}/${r.endUser}/${name}`}>
                  <td className="strong min-w-32 max-w-96 break-words">{name}{outside(r) && <span className="ml-1.5"><OutsideTag /></span>}</td>
                  <td className="num">{num(r.requests)}</td>
                  {shares && <td><Meter value={share(r)} width={70} label={`${name} 的占比`} /></td>}
                  <td className="num">{num(r.inputTokens)}</td>
                  {cached && <td className="num">{r.cachedTokens ? percent(r.cachedTokens / r.inputTokens) : <span className="muted">—</span>}</td>}
                  <td className="num">{num(r.outputTokens)}</td>
                  {reasoning && <td className="num">{r.reasoningTokens ? num(r.reasoningTokens) : <span className="muted">—</span>}</td>}
                  {images && <td className="num">{num(r.images ?? 0)}</td>}
                  {cost && <td className="num">{r.cost ? money(r.cost) : <span className="muted">—</span>}</td>}
                  <td className="num">{num(r.errors)}</td>
                  {rejected && <td className="num">{num(r.rejected ?? 0)}</td>}
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </>
  )
}
