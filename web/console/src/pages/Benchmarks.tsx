// SPDX-License-Identifier: Apache-2.0
// 压测：记录、发起、报告。报告的标题写结论。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Benchmark, BenchmarkInput, BenchmarkLevel, Capacity, SloMetric, SloTarget } from '../api/types.ts'
import { duration, kindLabel, num, percent } from '../lib/format.ts'
import { go, href } from '../lib/router.ts'
import { Ago, Btn, Callout, Code, LinkBtn, Load, Note, PageHead, Panel, Segmented, Spinner } from '../ui/basic.tsx'
import { Check, Field, Input, Select, Toolbar } from '../ui/form.tsx'
import { LineChart, metricTitle, toPoints } from '../ui/chart.tsx'
import { act, confirmDialog, Modal, ModalFoot, withConfirm } from '../ui/dialog.tsx'
import { ProjectFilter, useProjectScope } from '../ui/project.tsx'
import { BENCH_STATUS, OK, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'
import { Metric, Metrics } from '../ui/metric.tsx'

const ACTIVE = ['pending', 'preparing', 'running']
export const isActive = (b: Benchmark): boolean => ACTIVE.includes(b.state)
const SPEECH = ['asr', 'tts']
const MODES = [['auto', '自动找上限'], ['concurrency', '固定并发'], ['rate', '固定请求率']] as const
const PHASES: Record<BenchmarkLevel['phase'], string> = { fixed: '指定', ramp: '加压', refine: '细分', verify: '复测' }
const SLO: Record<SloMetric, [string, string]> = { ttft: ['首 token 延迟', 'ms'], tpot: ['输出 token 间隔', 'ms'], latency: ['请求延迟', 'ms'], rtf: ['实时率', ''] }

export const sloText = (items: readonly SloTarget[] | undefined): string =>
  items?.map((t) => `${SLO[t.metric][0]} P95 ≤ ${num(t.max, 2)} ${SLO[t.metric][1]}`.trim()).join('，') || '默认目标'

/** 对话类看 token 吞吐，语音看请求数。 */
export function capacityText(c: Capacity, type: string | undefined): string {
  const main = SPEECH.includes(type ?? '') || !c.tokenRate ? `${num(c.requestRate, 1)} 请求/秒` : `${num(c.tokenRate)} token/秒`
  return `${c.lowerBound ? '不低于 ' : ''}${main}`
}

const target = (b: Benchmark) => b.service ? `服务 ${b.service}` : `部署 ${b.deployment ?? '—'}${b.replicaTitle ? ` 的${b.replicaTitle}` : ''}`

/** 标题直接写结论。 */
export function verdict(b: Benchmark): string {
  if (b.state !== 'succeeded') return `${target(b)}：${BENCH_STATUS[b.state].text}`
  if (!b.capacity) return `${target(b)}：没有负载档位能达到延迟目标`
  return `${target(b)} 的安全容量${b.capacity.lowerBound ? '' : '是'} ${capacityText(b.capacity, b.type)}`
}

export function BenchmarksPage({ deployment }: { deployment?: string }) {
  const query = useQuery('benchmarks', () => api('get', '/benchmarks', { query: { limit: 100 } }))
  const { many, filter } = useProjectScope()
  const [creating, setCreating] = useState(deployment !== undefined)
  return (
    <>
      <PageHead title="压测" sub="施加受控负载，找出在延迟目标内能承受多少请求。结果会成为这组配置的容量档案，用来计算余量。">
        <Btn kind="primary" icon={Plus} need="bench.write" onClick={() => setCreating(true)}>新建压测</Btn>
      </PageHead>
      {many && <Toolbar><ProjectFilter /></Toolbar>}
      <Load query={query}>{(items) => <ListTable items={filter(items)} unit="条压测记录" empty="还没有压测记录" head={benchmarkHead(many)}>{(b) => <BenchmarkRow key={b.id} b={b} project={many} />}</ListTable>}</Load>
      {creating && <BenchmarkDialog deployment={deployment} onClose={() => { setCreating(false); if (deployment !== undefined) go(href('bench')) }} />}
    </>
  )
}

const benchmarkHead = (project?: boolean) => <tr><th>对象</th>{project && <th>项目</th>}<th>类型</th><th>负载</th><th>状态</th><th>安全容量</th><th>瓶颈</th><th>时间</th></tr>

function BenchmarkRow({ b, project }: { b: Benchmark; project?: boolean }) {
  return (
    <tr className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('bench', b.id))}>
      <td><a className="entity" href={href('bench', b.id)}>{b.service ?? b.deployment}</a><div className="small muted">{b.service ? '整个服务' : `修订 ${b.revision ?? '—'} 的一个副本`}</div></td>
      {project && <td className="small">{b.project}</td>}
      <td><span className="tag">{kindLabel(b.type)}</span></td>
      <td className="small">{b.shape ?? '—'}<div className="muted">{MODES.find(([m]) => m === b.mode)?.[1]}</div></td>
      <td><Status info={BENCH_STATUS[b.state]} />{b.message && b.state !== 'succeeded' && <div className="small muted">{b.message}</div>}</td>
      <td className="nowrap">{b.capacity ? capacityText(b.capacity, b.type) : '—'}{b.capacity?.unstable && <div className="small muted">结果不稳定</div>}</td>
      <td className="small">{b.bottleneck?.title ?? '—'}</td>
      <td className="small muted nowrap"><Ago at={b.createdAt} />{b.createdBy && <div>{b.createdBy}</div>}</td>
    </tr>
  )
}

/** 部署详情里的压测记录。 */
export const BenchmarkTable = ({ items }: { items: readonly Benchmark[] }) => (
  <div className="data-table"><table><thead>{benchmarkHead()}</thead><tbody>{items.map((b) => <BenchmarkRow key={b.id} b={b} />)}</tbody></table></div>
)

export function BenchmarkPage({ id }: { id: string }) {
  const query = useQuery(`benchmark/${id}`, () => api('get', '/benchmarks/{id}', { path: { id } }), 3000)
  const [again, setAgain] = useState(false)
  return (
    <Load query={query}>
      {(b) => {
        const cancel = () => act(() => api('post', '/benchmarks/{id}/cancel', { path: { id } }), '正在取消')
        const remove = async () => {
          const ok = await confirmDialog({ title: '删除这次压测？', body: <p>{b.profileId ? '它的容量档案会一起删除，对应的部署可能不再显示余量。' : '压测记录会删除，不能撤销。'}</p>, confirm: '删除', danger: true })
          if (ok && (await act(() => api('delete', '/benchmarks/{id}', { path: { id } }), '已删除'))) go(href('bench'))
        }
        return (
          <>
            <PageHead
              crumb={{ to: href('bench'), text: '压测' }}
              title={verdict(b)}
              facts={[
                ['状态', <Status key="s" info={BENCH_STATUS[b.state]} />],
                ['对象', b.service ? <a key="t" href={href('services')}>{b.service}</a> : b.deployment ? <a key="t" href={href('deployments', b.deployment, 'capacity')}>{b.deployment}</a> : '—'],
                ['负载', b.shape ?? '—'],
                ['方式', MODES.find(([m]) => m === b.mode)?.[1] ?? b.mode],
                ['延迟目标', sloText(b.slo)],
                ['用时', b.startedAt && b.finishedAt ? duration((Date.parse(b.finishedAt) - Date.parse(b.startedAt)) / 1000) : '—'],
              ]}
            >
              {isActive(b)
                ? <Btn need="bench.write" onClick={cancel}>取消</Btn>
                : <><Btn need="bench.write" disabled={b.state !== 'succeeded'} title="用同样的负载和目标再压一遍，并和这次对比" onClick={() => setAgain(true)}>回归压测</Btn><Btn need="bench.write" kind="danger" onClick={remove}>删除</Btn></>}
            </PageHead>
            {isActive(b) && <Callout title={<><Spinner /> {BENCH_STATUS[b.state].text}</>}><p>{b.message ?? '正在准备'}</p>{b.deployment && <p className="hint">被压的副本这时不接线上请求，结束后自动恢复。</p>}</Callout>}
            {b.state === 'failed' && <Callout tone="critical" title="压测失败"><p>{b.message}</p></Callout>}
            {b.warnings?.map((w) => <Note key={w} status={WARN}>{w}</Note>)}
            <Report b={b} />
            {again && <RegressionDialog b={b} onClose={() => setAgain(false)} />}
          </>
        )
      }}
    </Load>
  )
}

function Report({ b }: { b: Benchmark }) {
  const speech = SPEECH.includes(b.type)
  const xName = b.mode === 'rate' ? '每秒请求数' : '并发数'
  // 复测会产生同一负载的第二个点，曲线只取最后一次
  const curve = (pick: (l: BenchmarkLevel) => number | undefined) =>
    [...new Map(b.levels.flatMap((l) => { const v = pick(l); return v === undefined ? [] : [[l.load, v] as const] }))].sort((x, y) => x[0] - y[0])
  const c = b.capacity
  const main = b.slo?.[0]?.metric ?? (speech ? 'latency' : 'ttft')
  const metrics = (['ttft', 'tpot', 'latency', 'rtf'] as const).filter((m) => b.levels.some((l) => l[m]))
  return (
    <>
      {c && (
        <Metrics>
          {([
            ['安全容量', capacityText(c, b.type), c.unstable ? '两次复测差距超过 10%，结果不稳定' : c.lowerBound ? '没有压到上限，实际更高' : '在延迟目标内能承受的最大负载'],
            ['请求', `${num(c.requestRate, 2)} 次/秒`, c.concurrency ? `并发 ${num(c.concurrency)}` : ''],
            ...(c.outputTokenRate ? [['输出', `${num(c.outputTokenRate)} token/秒`, '不含输入'] as const] : []),
          ] as const).map(([label, value, foot]) => (
            <Metric key={label} label={label} value={value} foot={foot} />
          ))}
        </Metrics>
      )}
      {b.bottleneck && <Panel title={`瓶颈：${b.bottleneck.title}`}><p>{b.bottleneck.suggestion}</p></Panel>}
      {b.comparison && b.comparison.length > 0 && (
        <Panel title="和上一次对比" note={b.input?.baseline && <a href={href('bench', b.input.baseline)}>查看上一次</a>}>
          <div className="data-table"><table>
            <thead><tr><th>指标</th><th className="num">上一次</th><th className="num">这一次</th><th className="num">变化</th><th /></tr></thead>
            <tbody>{b.comparison.map((x) => (
              <tr key={x.metric}><td>{x.title}</td><td className="num">{num(x.before, 2)} {x.unit}</td><td className="num">{num(x.after, 2)} {x.unit}</td><td className="num">{x.change === undefined ? '—' : `${x.change > 0 ? '+' : ''}${num(x.change, 1)}%`}</td><td><Status info={x.worse ? { ...WARN, text: '变差' } : { ...OK, text: '正常' }} /></td></tr>
            ))}</tbody>
          </table></div>
        </Panel>
      )}
      {b.levels.length > 1 && (
        <div className="cols even">
          <LineChart title="吞吐" unit={speech ? '请求/秒' : 'token/秒'} xName={xName} lines={[{ name: '吞吐', points: curve((l) => (speech ? l.requestRate : l.tokenRate)) }]} />
          <LineChart title={SLO[main][0]} unit={SLO[main][1]} xName={xName} lines={(['p50', 'p95'] as const).map((p) => ({ name: p.toUpperCase(), points: curve((l) => l[main]?.[p]) }))} />
        </div>
      )}
      {b.levels.length > 0 && (
        <Panel title="每档结果" note="延迟是 P50 / P95，单位毫秒">
          <div className="data-table"><table>
            <thead><tr><th className="num">{xName}</th><th>阶段</th><th>达标</th><th className="num">请求</th><th className="num">出错</th><th className="num">请求/秒</th>{!speech && <th className="num">token/秒</th>}{metrics.map((m) => <th key={m} className="num">{SLO[m][0]}</th>)}<th className="num">满足目标</th><th className="num">KV 缓存</th><th className="num">算力利用率</th></tr></thead>
            <tbody>{b.levels.map((l, i) => (
              <tr key={i}>
                <td className="num strong">{num(l.load, 2)}{i === b.safeLevel && <div><span className="tag">安全容量</span></div>}</td>
                <td className="small">{PHASES[l.phase]}</td>
                <td><Status info={l.meetsSlo ? OK : { ...WARN, text: '未达标' }} /></td>
                <td className="num">{num(l.requests)}</td>
                <td className="num" title={l.errorSamples?.join('\n')}>{num(l.errors)}</td>
                <td className="num">{num(l.requestRate, 2)}</td>
                {!speech && <td className="num">{num(l.tokenRate)}</td>}
                {metrics.map((m) => <td key={m} className="num">{num(l[m]?.p50, 2)} / {num(l[m]?.p95, 2)}</td>)}
                <td className="num">{percent(l.sloShare)}</td>
                <td className="num">{l.peakKvUsage === undefined ? '—' : `${num(l.peakKvUsage)}%`}</td>
                <td className="num">{l.deviceUtilization === undefined ? '—' : `${num(l.deviceUtilization)}%`}</td>
              </tr>
            ))}</tbody>
          </table></div>
        </Panel>
      )}
      {[...Map.groupBy(b.timeline ?? [], (s) => s.name)].map(([name, list]) => (
        <LineChart key={name} title={metricTitle(name)} unit={list[0]?.unit ?? ''} lines={list.map((s) => ({ name: Object.values(s.labels ?? {}).join(' · ') || metricTitle(name), points: toPoints(s) }))} />
      ))}
      {(b.tool || b.command) && (
        <Panel title="测试条件">
          <dl className="facts">
            {([['工具', b.tool], ['镜像', b.image], ['压测容器在', b.node], ['修订', b.revision], ['发起人', b.createdBy]] as const).map(([k, v]) => <div key={k}><dt>{k}</dt><dd>{v ?? '—'}</dd></div>)}
          </dl>
          {b.command && <div className="mt"><Code text={b.command} fixed /></div>}
        </Panel>
      )}
    </>
  )
}

const start = (body: BenchmarkInput) =>
  act(async () => {
    const created = await withConfirm('会影响线上服务', '仍然压测', (confirm) => api('post', '/benchmarks', { body: { ...body, confirm } }))
    go(href('bench', created.id))
  }, '压测已开始')

function RegressionDialog({ b, onClose }: { b: Benchmark; onClose: () => void }) {
  return (
    <Modal title="回归压测" size="sm" onClose={onClose}>
      <p className="mt">用同样的负载、方式和目标，再压一遍{target(b)}，并和这次的结果对比。适合在换引擎版本或改参数之后使用。</p>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="bench.write" onClick={() => start({ mode: b.mode, deployment: b.deployment, service: b.service, baseline: b.id })}>开始</Btn></ModalFoot>
    </Modal>
  )
}

export function BenchmarkDialog({ deployment, onClose }: { deployment?: string; onClose: () => void }) {
  const deployments = useDeployments().data ?? []
  const services = useServices().data ?? []
  const [on, setOn] = useState<'deployment' | 'service'>('deployment')
  const [picked, setPicked] = useState(deployment ?? '')
  const [mode, setMode] = useState<Benchmark['mode']>('auto')
  const [levels, setLevels] = useState('1 4 16 64')
  const [most, setMost] = useState('')
  const [kind, setKind] = useState<'synthetic' | 'shape'>('synthetic')
  const [f, setF] = useState({ inputTokens: '', outputTokens: '', sharedPrefixTokens: '', hours: '', levelSeconds: '', warmupSeconds: '', voice: '' })
  const [language, setLanguage] = useState<'zh' | 'en'>('zh')
  const [own, setOwn] = useState(false)
  const [slo, setSlo] = useState<Partial<Record<SloMetric, string>>>({})
  // 图片生成还不能压测
  const list = (on === 'deployment' ? deployments.filter((d) => d.ready > 0) : services.filter((s) => s.state !== 'unavailable')).filter((x) => x.kind !== 'image')
  const chosen = list.find((x) => x.name === picked) ?? list[0]
  const type = chosen?.kind
  const speech = SPEECH.includes(type ?? '')
  const metrics: SloMetric[] = type === 'asr' ? ['rtf', 'ttft', 'latency'] : type === 'tts' ? ['ttft', 'rtf', 'latency'] : type === 'embedding' || type === 'rerank' ? ['latency'] : ['ttft', 'tpot', 'latency']
  const values = levels.split(/[\s,，、]+/).filter(Boolean).map(Number)
  const badLevels = mode !== 'auto' && (values.length === 0 || values.some((v) => !(v > 0) || (mode === 'concurrency' && !Number.isInteger(v))))
  const int = (text: string) => (text.trim() === '' ? undefined : Math.max(0, Math.floor(Number(text) || 0)))
  const field = (label: string, key: keyof typeof f, placeholder: string) => <Field label={label}><Input type="number" min={0} value={f[key]} placeholder={placeholder} onChange={(e) => setF({ ...f, [key]: e.target.value })} /></Field>
  const targets = own ? metrics.flatMap((metric) => (Number(slo[metric]) > 0 ? [{ metric, max: Number(slo[metric]) }] : [])) : []
  const submit = () => start({
    [on]: chosen?.name,
    mode,
    ...(mode === 'auto' ? { maxConcurrency: int(most) } : { levels: values }),
    ...(speech ? {} : { load: kind === 'shape' ? { kind, hours: int(f.hours) } : { kind, inputTokens: int(f.inputTokens), outputTokens: int(f.outputTokens), sharedPrefixTokens: int(f.sharedPrefixTokens) } }),
    ...(type === 'tts' ? { language, voice: f.voice.trim() || undefined } : {}),
    ...(targets.length ? { slo: targets } : {}),
    levelSeconds: int(f.levelSeconds),
    warmupSeconds: int(f.warmupSeconds),
  })
  return (
    <Modal title="新建压测" size="lg" onClose={onClose}>
      <div className="mt"><Segmented label="压什么" value={on} options={[['deployment', '一个副本'], ['service', '整个服务']]} onChange={(v) => { setOn(v); setPicked('') }} /></div>
      <p className="hint">{on === 'deployment' ? '单独压部署的一个副本，压测期间它不接线上请求。结果会成为容量档案。' : '经过分流和负载均衡压整个服务，会和线上请求抢资源。'}</p>
      <Field label={on === 'deployment' ? '部署' : '服务'}>
        <Select value={chosen?.name ?? ''} onChange={(e) => setPicked(e.target.value)}>{list.map((x) => <option key={x.name} value={x.name}>{x.name}（{kindLabel(x.kind)}）</option>)}</Select>
      </Field>
      {list.length === 0 && <Note status={WARN}>没有正在运行的{on === 'deployment' ? '部署' : '服务'}可以压测。</Note>}
      <h3 className="subhead">方式</h3>
      <div className="mt"><Segmented label="方式" value={mode} options={MODES} onChange={setMode} /></div>
      {mode === 'auto'
        ? <Field label="最大并发（可选）" hint="逐步加压，直到延迟超过目标，再在附近细分和复测。"><Input type="number" min={1} value={most} placeholder="512" onChange={(e) => setMost(e.target.value)} /></Field>
        : <Field label={mode === 'rate' ? '每秒请求数，用空格分开' : '并发数，用空格分开'}><Input value={levels} onChange={(e) => setLevels(e.target.value)} /></Field>}
      {!speech && (
        <>
          <h3 className="subhead">负载</h3>
          <div className="mt"><Segmented label="负载" value={kind} options={[['synthetic', '指定长度'], ['shape', '按线上流量形状']]} onChange={setKind} /></div>
          {kind === 'shape' ? field('取最近多少小时的流量', 'hours', '24') : <div className="grid3">{field('输入 token', 'inputTokens', '1024')}{field('输出 token', 'outputTokens', '256')}{field('相同前缀 token', 'sharedPrefixTokens', '0')}</div>}
        </>
      )}
      {speech && <p className="hint">语音用内置的{type === 'asr' ? '音频' : '文本'}压测。</p>}
      {type === 'tts' && <div className="grid2"><Field label="文本语言"><Select value={language} onChange={(e) => setLanguage(e.target.value as typeof language)}><option value="zh">中文</option><option value="en">英文</option></Select></Field><Field label="音色（可选）"><Input value={f.voice} onChange={(e) => setF({ ...f, voice: e.target.value })} /></Field></div>}
      <Check checked={own} onChange={setOwn}>自己定延迟目标（不选用{kindLabel(type)}类模型的默认目标）</Check>
      {own && <div className="grid3">{metrics.map((m) => <Field key={m} label={`${SLO[m][0]} P95 不超过${SLO[m][1] && `（${SLO[m][1]}）`}`}><Input type="number" min={0} step="any" value={slo[m] ?? ''} onChange={(e) => setSlo({ ...slo, [m]: e.target.value })} /></Field>)}</div>}
      <details className="mt"><summary>时长</summary><div className="grid2">{field('每档时长（秒）', 'levelSeconds', '60')}{field('预热时长（秒）', 'warmupSeconds', '30')}</div></details>
      {badLevels && <Note status={WARN}>档位要写成大于 0 的数，用空格分开；并发数要是整数。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="bench.write" disabled={!chosen || badLevels || (own && targets.length === 0)} onClick={submit}>开始压测</Btn></ModalFoot>
    </Modal>
  )
}

export const StartBenchmark = ({ deployment }: { deployment: string }) => <LinkBtn small need="bench.write" to={`${href('bench')}?deployment=${encodeURIComponent(deployment)}`}>开始压测</LinkBtn>
