// SPDX-License-Identifier: Apache-2.0
// 失败的和慢的请求。按编号查到一个时，直接展开由谁处理、卡在哪一步；筛选条件写在地址里，可以发给别人。
import { api } from '../api/client.ts'
import { useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { RequestLog } from '../api/types.ts'
import { dateTime, num } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { advice, reason, span, STAGES } from '../lib/requests.ts'
import { href, setQuery, useRoute } from '../lib/router.ts'
import { externalOf, targetHref, targetText } from '../lib/targets.ts'
import { callerName } from '../lib/usage.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { Ago, Btn, Empty, Load, Meter, Note, PageHead, Panel, Segmented } from '../ui/basic.tsx'
import { Search, Select, Toolbar } from '../ui/form.tsx'
import { PersonFilter, ProjectFilter, useProjectScope } from '../ui/project.tsx'
import { BAD, Status, WARN, type StatusInfo } from '../ui/status.tsx'
import { ListTable, usePaging } from '../ui/table.tsx'

const RANGES = [['hour', '近 1 小时', 1], ['day', '近 24 小时', 24], ['week', '近 7 天', 24 * 7]] as const
const KINDS = [['all', '全部'], ['failed', '失败'], ['slow', '慢']] as const

const result = (r: RequestLog): StatusInfo =>
  !r.code ? { ...WARN, text: '慢' } : r.status === 499 ? { ...WARN, text: '调用方断开' } : r.status < 400 ? { ...BAD, text: '中途断开' } : { ...BAD, text: `失败 ${r.status}` }

const link = (r: RequestLog) => `${href('requests')}?q=${encodeURIComponent(r.id)}`

function Handler({ r }: { r: RequestLog }) {
  if (!r.deployment) return <span className="muted">还没到副本</span>
  return <><a href={targetHref(r.deployment)}>{targetText(r.deployment)}</a>{externalOf(r.deployment) === undefined && ` 副本 #${r.replica}`}{(r.attempts ?? 1) > 1 && <span className="muted">，换过 {(r.attempts ?? 1) - 1} 次</span>}</>
}

export function RequestsPage() {
  const { query } = useRoute()
  const id = useDebounced(query.get('q') ?? '').trim()
  return (
    <>
      <PageHead title="请求记录" sub="失败的和慢的请求，保留 7 天。编号在响应头 X-Request-Id 和错误信息里。没有提示词和回答。" />
      {id ? <><Toolbar><Search label="按请求编号查" /><Btn onClick={() => setQuery({ q: undefined })}>看全部</Btn></Toolbar><Found id={id} /></> : <List />}
    </>
  )
}

function List() {
  const { query } = useRoute()
  const { page, size } = usePaging()
  const { project, many } = useProjectScope()
  const [platform, canKeys] = [useCan('platform.read'), useCan('key.read')]
  const keys = useQuery(canKeys ? 'api-keys' : null, () => api('get', '/api-keys')).data ?? []
  const services = useServices().data ?? []
  const range = RANGES.find(([key]) => key === query.get('range')) ?? RANGES[1]
  const kind = KINDS.find(([key]) => key === query.get('kind'))?.[0] ?? 'all'
  const [key, service, person] = [query.get('key') ?? '', query.get('service') ?? '', query.get('user') ?? '']
  const pick = (patch: Record<string, string>) => setQuery({ ...patch, page: undefined })
  const rows = useQuery(`requests/${[range[0], kind, key, service, person, project, page, size].join('/')}`, () => api('get', '/requests', {
    query: { kind: kind === 'all' ? undefined : kind, key: key || undefined, service: service || undefined, user: person || undefined, project: project || undefined, since: new Date(Date.now() - range[2] * 3600_000).toISOString(), limit: size, offset: (page - 1) * size },
  }), 10_000)
  return (
    <>
      <Toolbar>
        <Search label="按请求编号查" />
        <div><Segmented label="时间范围" value={range[0]} options={RANGES.map(([k, text]) => [k, text] as const)} onChange={(v) => pick({ range: v === 'day' ? '' : v })} /></div>
        <div><Segmented label="种类" value={kind} options={KINDS} onChange={(v) => pick({ kind: v === 'all' ? '' : v })} /></div>
        <ProjectFilter />
        {canKeys && <Select aria-label="密钥" className="w-auto min-w-36" value={key} onChange={(e) => pick({ key: e.target.value })}><option value="">全部密钥</option>{keys.map((k) => <option key={k.id} value={k.id}>{k.name}</option>)}</Select>}
        <PersonFilter value={person} onChange={(user) => pick({ user })} seen={(rows.data?.items ?? []).map((r) => r.user)} />
        <Select aria-label="服务" className="w-auto min-w-36" value={service} onChange={(e) => pick({ service: e.target.value })}><option value="">全部服务</option>{services.map((s) => <option key={s.name}>{s.name}</option>)}</Select>
      </Toolbar>
      <Load query={rows}>
        {({ items, total, omittedFailed = 0, omittedSlow = 0 }) => (
          <>
            {omittedFailed + omittedSlow > 0 && <Note status={WARN}>这段时间还有 {num(omittedFailed)} 个失败的、{num(omittedSlow)} 个慢的请求超过了每分钟的上限，只计了数，查不到详情。</Note>}
            <ListTable items={items} total={total} unit="个请求" empty="这段时间没有失败的或慢的请求" head={<tr><th>时间</th><th>结果</th><th>原因</th><th>服务</th><th>密钥</th>{many && !project && <th>项目</th>}{platform && <th>由谁处理</th>}<th className="num">首 token</th><th className="num">总时间</th><th>编号</th></tr>}>
              {(r) => (
                <tr key={`${r.time}/${r.id}`}>
                  <td className="nowrap"><Ago at={r.time} /></td>
                  <td className="nowrap"><Status info={result(r)} /></td>
                  <td>{reason(r)}</td>
                  <td className="strong nowrap">{r.service || <span className="muted">{r.model || '—'}</span>}</td>
                  <td className="nowrap">{callerName(r) || <span className="muted">密钥不对</span>}</td>
                  {many && !project && <td className="nowrap">{r.project || '—'}</td>}
                  {platform && <td className="nowrap"><Handler r={r} /></td>}
                  <td className="num nowrap">{r.stream && r.ttftMs ? span(r.ttftMs) : '—'}</td>
                  <td className="num nowrap">{span(r.latencyMs)}</td>
                  <td className="mono small"><a href={link(r)} title={r.id} className="block max-w-44 truncate">{r.id}</a></td>
                </tr>
              )}
            </ListTable>
          </>
        )}
      </Load>
    </>
  )
}

function Found({ id }: { id: string }) {
  const query = useQuery(`request/${id}`, () => api('get', '/requests', { query: { id, limit: 20 } }), 5000)
  return (
    <Load query={query}>
      {({ items, total }) => (
        <>
          {items.length === 0 && (
            <Panel><Empty>
              没有找到 {id}。刚发生的请求要等几秒。
              <br />也可能是：它成功了而且不慢；超过了每分钟的上限，只计了数；已经超过 7 天；或不属于你的项目。
            </Empty></Panel>
          )}
          {total > 1 && <Note>有 {num(total)} 个请求用了同一个编号，编号是调用方自己写的。{total > items.length && `这里是最近的 ${items.length} 个。`}</Note>}
          {items.map((r) => <Detail key={`${r.time}/${r.replicaId}`} r={r} />)}
        </>
      )}
    </Load>
  )
}

function Detail({ r }: { r: RequestLog }) {
  const next = advice(r)
  const platform = useCan('platform.read')
  const passed = STAGES.filter(([key]) => key === r.stage || (r.stages[key] ?? 0) > 0)
  return (
    <Panel title={<Status info={result(r)} />} note={dateTime(r.time)} more={<span className="mono wrap-anywhere">{r.id}</span>}>
      <p><b>{reason(r)}。</b>{next}</p>
      <dl className="facts mt">
        <div><dt>服务</dt><dd>{r.service || (r.model ? `${r.model}（没有这个服务，或密钥不能用它）` : '—')}</dd></div>
        <div><dt>密钥</dt><dd>{callerName(r) || '密钥不对'}</dd></div>
        {r.project && <div><dt>项目</dt><dd>{r.project}</dd></div>}
        {platform && <div><dt>由谁处理</dt><dd><Handler r={r} /></dd></div>}
        {platform && <div><dt>网关</dt><dd>{r.gateway || '—'}</dd></div>}
        <div><dt>接口</dt><dd className="mono small">{r.endpoint}</dd></div>
        <div><dt>总时间</dt><dd>{span(r.latencyMs)}</dd></div>
        {r.stream && r.ttftMs ? <div><dt>首 token</dt><dd>{span(r.ttftMs)}</dd></div> : null}
        {(r.inputTokens || r.outputTokens) ? <div><dt>输入 / 输出 token</dt><dd>{num(r.inputTokens ?? 0)} / {num(r.outputTokens ?? 0)}</dd></div> : null}
        {r.code && <div><dt>错误代码</dt><dd className="mono small">{r.code}</dd></div>}
      </dl>
      <div className="data-table mt">
        <table>
          <thead><tr><th>步骤</th><th className="hidden sm:table-cell">占比</th><th className="num">用时</th><th><span className="sr-only">结果</span></th></tr></thead>
          <tbody>
            {passed.map(([key, text, hint]) => (
              <tr key={key}>
                <td><span className={key === r.stage ? 'strong nowrap' : 'nowrap'}>{text}</span>{hint && <div className="small muted">{hint}</div>}</td>
                <td className="hidden sm:table-cell"><Meter value={r.latencyMs ? (r.stages[key] ?? 0) / r.latencyMs : 0} width={140} label={`${text}占总时间`} /></td>
                <td className="num nowrap">{span(r.stages[key] ?? 0)}</td>
                <td className="nowrap">{key === r.stage && <Status info={r.code ? { ...BAD, text: '停在这一步' } : { ...WARN, text: '最慢的一步' }} />}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {r.deployment && externalOf(r.deployment) === undefined && <p className="small muted mt">要在<a href={href('deployments', r.deployment, 'logs')}>副本日志</a>里搜到这个编号，先在部署的启动参数里打开“记录请求编号”。</p>}
    </Panel>
  )
}
