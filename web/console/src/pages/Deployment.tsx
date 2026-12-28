// SPDX-License-Identifier: Apache-2.0
import { Copy, KeyRound, MessageSquare, Pencil } from 'lucide-react'
import { useState } from 'react'
import { stringify } from 'yaml'
import { api } from '../api/client.ts'
import { useModels, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Deployment, Replica, Revision } from '../api/types.ts'
import { duration, gib, kindLabel, num, percent, shortHash, sourceLabel } from '../lib/format.ts'
import { useNow } from '../lib/clock.ts'
import { layoutText } from '../lib/layout.ts'
import { copyHref } from '../lib/hub.ts'
import { go, href } from '../lib/router.ts'
import { Ago, Btn, Callout, Code, Empty, LinkBtn, Load, Meter, Note, PageHead, Panel, seriesClass, Tabs } from '../ui/basic.tsx'
import { Field, Input, Select } from '../ui/form.tsx'
import { MetricCharts } from '../ui/chart.tsx'
import { act, confirmDialog, Modal, ModalFoot, withDowntime } from '../ui/dialog.tsx'
import { DiagnosisCard } from '../ui/DiagnosisCard.tsx'
import { LogView } from '../ui/LogView.tsx'
import { PhaseSteps, phaseLabel } from '../ui/phases.tsx'
import { headroomText } from '../ui/deployments.tsx'
import { DEPLOYMENT_STATUS, NEAR_LIMIT, replicaStatus, Status, WARN } from '../ui/status.tsx'
import { CapacityTab } from './Capacity.tsx'
import { CacheProgress } from './Models.tsx'
import { SnippetDialog } from './Services.tsx'
import { Metric, Metrics } from '../ui/metric.tsx'

const TABS = [['replicas', '副本'], ['metrics', '指标'], ['capacity', '容量'], ['logs', '日志'], ['revisions', '修订'], ['yaml', 'YAML']] as const

/** 和 `yaihub apply -f` 用的格式一致（07 号文档“声明式 YAML”）。 */
export function toYaml(d: Deployment): string {
  const { model, engine, engineVersion, ...rest } = d.spec
  return stringify({
    kind: 'Deployment', name: d.name, project: d.project, model, engine, engineVersion, replicas: d.replicas,
    ...(d.warmStandby ? { warmStandby: d.warmStandby } : {}), ...(d.priority ? { priority: d.priority } : {}), ...(d.maxInflight ? { maxInflight: d.maxInflight } : {}), ...rest,
  })
}

/** 会让副本重新加载模型的操作，执行前说明大概要多久。 */
export const reloadNote = (d: Deployment): string =>
  d.coldStartSeconds
    ? `每个新副本要重新加载模型，上一次实测的冷启动时间是 ${duration(d.coldStartSeconds)}。`
    : '每个新副本要重新加载模型，大模型可能需要几分钟到几十分钟。'

export const rollback = (d: Deployment, revision: number) =>
  act(async () => {
    const ok = await confirmDialog({
      title: `回滚到修订 ${revision}？`,
      body: <p>会用修订 {revision} 的配置滚动更新全部副本。{reloadNote(d)}</p>,
      confirm: '回滚',
    })
    if (!ok) return
    await withDowntime((allowDowntime) =>
      api('post', '/deployments/{name}/actions', { path: { name: d.name }, body: { action: 'rollback', revision, allowDowntime } }))
  })

export function DeploymentPage({ name, tab }: { name: string; tab: string }) {
  const deployment = useQuery(`deployment/${name}`, () => api('get', '/deployments/{name}', { path: { name } }))
  const replicas = useQuery(`replicas/${name}`, () => api('get', '/deployments/{name}/replicas', { path: { name } }))
  const [scaling, setScaling] = useState(false)
  return (
    <Load query={deployment}>
      {(d) => {
        const list = replicas.data ?? []
        const failed = list.filter((r) => r.state === 'failed' || (r.diagnosis && r.state !== 'running'))
        const used = [...new Set([...(d.services ?? []), ...(d.fallbackFor ?? [])])]
        const remove = async () => {
          const ok = await confirmDialog({
            title: `删除部署 ${d.name}？`,
            body: (
              <>
                <p>会停止全部 {d.replicas} 个副本并删除修订记录，不能撤销。模型缓存会保留。</p>
                {used.length > 0 && <Note status={WARN}>服务 {used.join('、')} 还在用它。先到“服务”里把它从分流和备用目标中去掉，才能删除。</Note>}
              </>
            ),
            confirm: '删除',
            danger: true,
          })
          if (ok && (await act(() => api('delete', '/deployments/{name}', { path: { name } }), '已删除'))) go(href('deployments'))
        }
        return (
          <>
            <PageHead
              crumb={{ to: href('deployments'), text: '部署' }}
              title={<><i className={`swatch ${seriesClass(d.color)}`} aria-hidden />{d.name}<Status info={DEPLOYMENT_STATUS[d.state]} />{d.nearLimit && <Status info={NEAR_LIMIT} />}</>}
              facts={[
                ['模型', `${d.spec.model.id} · ${sourceLabel(d.spec.model.source)}`],
                ['类型', kindLabel(d.kind)],
                ['引擎', `${d.spec.engine} ${d.spec.engineVersion}`],
                ['每副本', layoutText(d.spec.resources)],
                ['项目', d.project ? <a key="p" href={href('projects', d.project)}>{d.project}</a> : '—'],
                ['副本', `${d.ready} / ${d.replicas} 运行中${d.warmStandby ? `，温备 ${d.warmReady ?? 0} / ${d.warmStandby}` : ''}`],
                ['余量', <a key="h" href={href('deployments', d.name, 'capacity')}>{headroomText(d)}</a>],
                ...(d.maxInflight ? [['同时处理', <a key="m" href={href('deployments', d.name, 'capacity')}>每个副本 {num(d.maxInflight)} 个请求</a>] as const] : []),
                ...(d.priority ? [['优先级', d.priority] as const] : []),
                ...(d.spec.adapters?.length ? [['适配器', d.spec.adapters.map((a) => a.name).join('、')] as const] : []),
                ['服务', d.services?.length ? <a href={href('services')}>{d.services.join('、')}</a> : '未关联'],
                ...(d.fallbackFor?.length ? [['备用', <a key="f" href={href('services')}>{d.fallbackFor.join('、')} 的备用目标</a>] as const] : []),
                ['修订', d.revision],
                ['冷启动', d.coldStartSeconds ? duration(d.coldStartSeconds) : '还没有实测'],
              ]}
            >
              <Btn need="deployment.write" onClick={() => setScaling(true)}>扩缩</Btn>
              <LinkBtn need="deployment.write" icon={Pencil} to={href('deploy-edit', d.name)}>编辑</LinkBtn>
              <LinkBtn need="deployment.write" icon={Copy} to={copyHref(d.name)}>复制</LinkBtn>
              <Btn need="deployment.write" kind="danger" onClick={remove}>删除</Btn>
            </PageHead>
            {d.ready > 0 && <NextSteps d={d} />}
            {failed.map((r) => <DiagnosisCard key={r.id} deployment={d} replica={r} />)}
            {d.rollout && <RolloutCard d={d} replicas={list} />}
            {d.state === 'waiting' && !d.rollout && (
              <Callout title="正在等待资源">
                <p>{d.message ?? '没有节点能放下这个副本。有空闲资源后会自动启动。'}</p>
                <div className="row mt"><LinkBtn small to={href('nodes')}>查看节点</LinkBtn><LinkBtn small need="deployment.write" to={href('deploy-edit', d.name)}>调整资源</LinkBtn></div>
              </Callout>
            )}
            {d.nearLimit && (
              <Callout tone="warn" title="接近上限">
                <p>{d.nearLimitReason ?? '引擎信号显示这个部署快要处理不过来了。'}</p>
                <div className="row mt"><Btn small need="deployment.write" onClick={() => setScaling(true)}>增加副本</Btn><LinkBtn small to={href('deployments', d.name, 'metrics')}>查看指标</LinkBtn></div>
              </Callout>
            )}
            <Tabs current={tab} items={TABS.map(([key, text]) => [key, text, href('deployments', d.name, key)])} />
            {tab === 'replicas' && <Load query={replicas}>{(items) => <Replicas d={d} items={items} />}</Load>}
            {tab === 'metrics' && <MetricsTab name={name} replicas={list} />}
            {tab === 'capacity' && <CapacityTab d={d} />}
            {tab === 'logs' && <LogView deployment={name} replicas={list} />}
            {tab === 'revisions' && <Revisions d={d} />}
            {tab === 'yaml' && (
              <Panel title="YAML" note={<>和界面上的配置等价，可以用 <code>yaihub apply -f</code> 提交</>}><Code text={toYaml(d)} /></Panel>
            )}
            {scaling && <ScaleDialog d={d} onClose={() => setScaling(false)} />}
          </>
        )
      }}
    </Load>
  )
}

/** 刚建好的部署就绪后，原地给出接下来要做的事。已经有请求进来或过了一天就不再显示。 */
function NextSteps({ d }: { d: Deployment }) {
  const services = useServices().data
  const [code, setCode] = useState(false)
  const now = useNow()
  const service = services?.find((s) => d.services?.includes(s.name))
  if (!services || d.revision > 1 || !d.createdAt || now - Date.parse(d.createdAt) > 86_400_000 || (service?.requestsPerMinute ?? 0) > 0) return null
  return (
    <Callout status={{ ...DEPLOYMENT_STATUS.running }} title="已就绪，可以调用了">
      {service ? <p>调用方在 <code>model</code> 字段里填 <code>{service.name}</code>。</p> : <p>还没有服务指向这个部署。先在“服务”页建一个，调用方才能访问。</p>}
      <div className="row mt">
        {service ? (
          <>
            <LinkBtn small icon={MessageSquare} to={`${href('playground')}?service=${encodeURIComponent(service.name)}`}>去体验</LinkBtn>
            <Btn small onClick={() => setCode(true)}>调用代码</Btn>
          </>
        ) : <LinkBtn small to={href('services')}>去建服务</LinkBtn>}
        <LinkBtn small icon={KeyRound} to={href('keys')} need="key.write">新建密钥</LinkBtn>
      </div>
      {code && service && <SnippetDialog service={service} onClose={() => setCode(false)} />}
    </Callout>
  )
}

/** 正在下载模型时，显示下载了多少、还要多久。 */
function Downloading({ d, node }: { d: Deployment; node: string }) {
  const cache = useModels().data?.find((m) => m.name === d.spec.model.id && m.source === d.spec.model.source)?.caches.find((c) => c.node === node)
  return cache?.state === 'downloading' ? <div className="mt"><CacheProgress cache={cache} /></div> : null
}

function RolloutCard({ d, replicas }: { d: Deployment; replicas: readonly Replica[] }) {
  const r = d.rollout
  if (!r) return null
  const coming = replicas.find((item) => item.revision === r.to && item.state === 'starting')
  const member = coming?.members[0]
  return (
    <Callout tone={r.blocked ? 'warn' : 'info'} status={r.blocked ? WARN : DEPLOYMENT_STATUS.updating} title={`${r.blocked ? '滚动更新在等待' : '正在滚动更新'}：修订 ${r.from} → ${r.to}`}>
      <div className="row">
        <span>已替换 {r.updated} / {r.total} 个副本</span>
        <Meter value={r.updated / Math.max(1, r.total)} width={220} label="滚动更新进度" />
      </div>
      {coming && member && <p className="small mt">新副本 #{coming.index} 在 {member.node}：{phaseLabel(member.phase)} {member.progress ? percent(member.progress) : ''}</p>}
      {r.blocked ? <p className="mt">{r.blocked}</p> : <p className="hint">新副本就绪并加入网关后，再排空并停掉一个旧副本，直到全部替换。旧副本在此期间照常服务。</p>}
      <div className="row mt">
        {r.blocked && (
          <Btn small need="deployment.write" onClick={async () => {
            const ok = await confirmDialog({ title: '允许先停旧副本？', body: <p>旧副本会先停止，新副本就绪之前无法处理请求。{reloadNote(d)}</p>, confirm: '允许中断并继续', danger: true })
            if (ok) await act(() => api('post', '/deployments/{name}/actions', { path: { name: d.name }, body: { action: 'allowDowntime' } }), '更新继续进行')
          }}>允许中断并继续</Btn>
        )}
        <Btn small kind="ghost" need="deployment.write" onClick={() => rollback(d, r.from)}>取消并回滚到修订 {r.from}</Btn>
      </div>
    </Callout>
  )
}

function Replicas({ d, items }: { d: Deployment; items: readonly Replica[] }) {
  if (items.length === 0) return <Panel><Empty>{d.replicas === 0 ? '副本数是 0，部署已停止。' : '还没有副本'}</Empty></Panel>
  const restart = async (r: Replica) => {
    const ok = await confirmDialog({
      title: `重启副本 #${r.index}？`,
      body: <p>它会先停止接收新请求，再重新启动。{reloadNote(d)}{d.ready <= 1 && ' 这是唯一可用的副本，重启期间服务会中断。'}</p>,
      confirm: '重启',
      danger: d.ready <= 1,
    })
    if (ok) await act(() => api('post', '/deployments/{name}/replicas/{id}/restart', { path: { name: d.name, id: r.id } }), '已请求重启')
  }
  return items.map((r) => (
    <Panel
      key={r.id}
      title={`副本 #${r.index}`}
      note={<><Status info={replicaStatus(r)} />&emsp;修订 {r.revision}</>}
      actions={
        <span className="row">
          {r.readyAt && r.state === 'running' && <span className="small muted">运行自 <Ago at={r.readyAt} /></span>}
          <LinkBtn small kind="ghost" to={`${href('deployments', d.name, 'logs')}?replica=${encodeURIComponent(r.id)}`}>日志</LinkBtn>
          <Btn small kind="ghost" need="deployment.write" onClick={() => restart(r)}>重启</Btn>
        </span>
      }
    >
      {r.reason && <p className="small muted">{r.reason}</p>}
      {r.standby && <p className="small muted">{r.state === 'running' ? '已加载好，不接请求。有副本不可用时会立即顶上。' : '这是温备副本，就绪后也不接请求。'}</p>}
      {r.state === 'draining' && r.drainDeadline && <p className="small muted">还有 {num(r.inflight ?? 0)} 个在途请求，最晚 <Drain deadline={r.drainDeadline} />停止</p>}
      {r.members.map((m) => {
        const showPhase = m.phase !== undefined && (r.state === 'starting' || r.state === 'failed')
        const s = m.metrics
        return (
          <div key={m.rank} className={r.members.length > 1 ? 'inset' : undefined}>
            <dl className="facts">
              {r.members.length > 1 && <div><dt>成员</dt><dd>{m.rank} 号{m.rank === 0 && '（主）'}</dd></div>}
              <div><dt>节点</dt><dd><a href={href('nodes', m.node)}>{m.node}</a></dd></div>
              <div><dt>加速卡</dt><dd>{m.deviceIndexes?.length ? `卡 ${m.deviceIndexes.join('、')}` : m.devices.length ? `${m.devices.length} 张` : '已释放'}</dd></div>
              {r.state === 'running' && (
                <>
                  <div><dt>在途请求</dt><dd>{num(r.inflight ?? 0)}</dd></div>
                  {(r.sessions || d.spec.maxSessions) ? <div><dt>实时会话</dt><dd>{num(r.sessions ?? 0)}{d.spec.maxSessions ? ` / ${num(d.spec.maxSessions)}` : ''}</dd></div> : null}
                  <div><dt>运行 / 排队</dt><dd>{s ? `${num(s.running)} / ${num(s.waiting)}` : '—'}</dd></div>
                  <div><dt>KV 缓存</dt><dd>{percent(s?.kvUsage)}</dd></div>
                  <div><dt>内存</dt><dd>{gib(s?.memoryBytes)}</dd></div>
                </>
              )}
              {(m.attempt ?? 0) > 1 && <div><dt>第几次尝试</dt><dd>{m.attempt}</dd></div>}
            </dl>
            {showPhase && <PhaseSteps phase={m.phase} progress={m.progress} failed={r.state === 'failed'} />}
            {showPhase && m.phase === 'prepare_model' && r.state === 'starting' && <Downloading d={d} node={m.node} />}
            {m.message && <p className="small muted mt">{m.message}</p>}
            {m.command && <details className="mt small"><summary>等价命令</summary><div className="mt"><Code text={m.command} fixed /></div></details>}
          </div>
        )
      })}
      {r.members.length === 0 && r.state === 'waiting' && <p className="small">还没有找到能放下它的节点。</p>}
      {r.placementReasons && r.placementReasons.length > 0 && (
        <details className="mt small"><summary>为什么放在这里</summary>{r.placementReasons.map((text) => <Note key={text}>{text}</Note>)}</details>
      )}
    </Panel>
  ))
}

function Drain({ deadline }: { deadline: string }) {
  const at = new Date(deadline)
  return <span title={at.toLocaleString('zh-CN')}>{at.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })} </span>
}

function MetricsTab({ name, replicas }: { name: string; replicas: readonly Replica[] }) {
  const [minutes, setMinutes] = useState(60)
  const query = useQuery(`metrics/${name}/${minutes}`, () => api('get', '/deployments/{name}/metrics', { path: { name }, query: { minutes } }), 15_000)
  const stats = replicas.flatMap((r) => r.members.map((m) => m.metrics)).filter((m) => m !== undefined)
  const total = (pick: (m: (typeof stats)[number]) => number | undefined) => {
    const known = stats.map(pick).filter((v) => v !== undefined)
    return known.length ? known.reduce((sum, v) => sum + v, 0) : stats.length ? undefined : 0
  }
  const kv = stats.map((m) => m.kvUsage).filter((v) => v !== undefined)
  const now = [
    ['运行中请求', num(total((m) => m.running)), '引擎上报'],
    ['排队请求', num(total((m) => m.waiting)), '引擎上报'],
    ['KV 缓存', kv.length ? percent(Math.max(...kv)) : '—', '占用最高的副本'],
    ['抢占次数', num(total((m) => m.preemptions)), '启动以来累计'],
  ] as const
  return (
    <>
      <Metrics>
        {now.map(([label, value, foot]) => (
          <Metric key={label} label={label} value={value} foot={foot} />
        ))}
      </Metrics>
      <div className="row end"><RangeSelect value={minutes} onChange={setMinutes} /></div>
      <Load query={query}>{(series) => <MetricCharts series={series} />}</Load>
    </>
  )
}

export function RangeSelect({ value, onChange }: { value: number; onChange: (minutes: number) => void }) {
  return (
    <Select aria-label="时间范围" className="w-auto min-w-36" value={value} onChange={(e) => onChange(Number(e.target.value))}>
      <option value={30}>近 30 分钟</option><option value={60}>近 1 小时</option><option value={360}>近 6 小时</option><option value={1440}>近 24 小时</option>
    </Select>
  )
}

function Revisions({ d }: { d: Deployment }) {
  const query = useQuery(`revisions/${d.name}/${d.revision}`, () => api('get', '/deployments/{name}/revisions', { path: { name: d.name } }), 0)
  return <Load query={query}>{(items) => <RevisionList d={d} items={items.toSorted((a, b) => b.number - a.number)} />}</Load>
}

function RevisionList({ d, items }: { d: Deployment; items: readonly Revision[] }) {
  const [from, setFrom] = useState(items[1]?.number ?? items[0]?.number ?? 1)
  const [to, setTo] = useState(items[0]?.number ?? 1)
  const compare = from !== to
  const diff = useQuery(
    compare ? `diff/${d.name}/${from}/${to}` : null,
    () => api('get', '/deployments/{name}/revisions/diff', { path: { name: d.name }, query: { from, to } }),
    0,
  )
  const pick = (label: string, value: number, set: (n: number) => void) => (
    <Select aria-label={label} className="w-auto max-w-full" value={value} onChange={(e) => set(Number(e.target.value))}>
      {items.map((r) => <option key={r.number} value={r.number}>修订 {r.number}{r.number === d.revision ? '（当前）' : ''}</option>)}
    </Select>
  )
  return (
    <>
      <Panel title="修订记录" note="每次修改部署都会产生一份不可变的修订">
        {items.map((r) => (
          <div className="item" key={r.number}>
            <div>
              <b>修订 {r.number}</b> {r.number === d.revision && <span className="tag">当前</span>}
              <div className="small muted">{r.spec.engine} {r.spec.engineVersion} · <span className="mono">{r.image}</span></div>
              <div className="small muted">模型版本 {shortHash(r.spec.model.revision ?? '未固定')} · {layoutText(r.spec.resources)}</div>
            </div>
            <div className="row">
              <span className="small muted"><Ago at={r.createdAt} />{r.createdBy ? ` · ${r.createdBy}` : ''}</span>
              {r.number !== d.revision && (
                <>
                  <Btn small kind="ghost" onClick={() => { setFrom(r.number); setTo(d.revision) }}>和当前对比</Btn>
                  <LinkBtn small kind="ghost" need="deployment.write" to={copyHref(d.name, r.number)}>复制成新部署</LinkBtn>
                  <Btn small need="deployment.write" onClick={() => rollback(d, r.number)}>回滚到此</Btn>
                </>
              )}
            </div>
          </div>
        ))}
      </Panel>
      {items.length > 1 && (
        <Panel title="对比" actions={<span className="row">{pick('从', from, setFrom)}<span className="muted">到</span>{pick('到', to, setTo)}</span>}>
          {compare ? (
            <Load query={diff}>
              {(changes) => changes.length === 0 ? <Empty>两份修订的配置相同</Empty> : (
                <div className="data-table">
                  <table>
                    <thead><tr><th>字段</th><th>修订 {from}</th><th>修订 {to}</th></tr></thead>
                    <tbody>
                      {changes.map((c) => (
                        <tr key={c.field}><td className="mono small">{c.field}</td><td className="mono small muted">{c.from || '（无）'}</td><td className="mono small">{c.to || '（无）'}</td></tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </Load>
          ) : <Empty>选两份不同的修订</Empty>}
        </Panel>
      )}
    </>
  )
}

function ScaleDialog({ d, onClose }: { d: Deployment; onClose: () => void }) {
  const [count, setCount] = useState(String(d.replicas))
  const value = Number(count)
  const valid = count !== '' && Number.isInteger(value) && value >= 0
  const save = async () => {
    if (value === 0) {
      const ok = await confirmDialog({ title: '停止全部副本？', body: <p>副本数为 0 时，这个部署不再处理请求。</p>, confirm: '停止', danger: true })
      if (!ok) return
    }
    const done = await act(
      () => withDowntime((allowDowntime) =>
        api('post', '/deployments/{name}/actions', { path: { name: d.name }, body: { action: 'scale', replicas: value, allowDowntime } })),
      `副本数已改为 ${value}`,
    )
    if (done) onClose()
  }
  return (
    <Modal title={`扩缩 ${d.name}`} size="sm" onClose={onClose}>
      <Field label="副本数" hint={`${d.spec.resources?.memoryBudget ? `每个副本和其他副本共享一张卡，显存预算 ${d.spec.resources.memoryBudget}` : `每个副本占 ${layoutText(d.spec.resources)}`}。扩缩不产生新修订，减少副本时先排空再停止。`}>
        <Input type="number" min={0} value={count} onChange={(e) => setCount(e.target.value)} />
      </Field>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" disabled={!valid || value === d.replicas} onClick={save}>保存</Btn></ModalFoot>
    </Modal>
  )
}
