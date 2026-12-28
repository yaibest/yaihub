// SPDX-License-Identifier: Apache-2.0
import { ArrowUp, Plus, X } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useCurrency, useDeployments, useExternals, useServices } from '../api/hooks.ts'
import { refreshAll } from '../api/query.ts'
import type { Deployment, Service } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { kindLabel, num, percent } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { fromPriceForm, priceText, toPriceForm, type PriceForm } from '../lib/price.ts'
import { href } from '../lib/router.ts'
import { curlFor, pythonFor, useGatewayUrl } from '../lib/snippets.ts'
import { targetHref, targetKey, targetText, type Target } from '../lib/targets.ts'
import { Ago, Btn, Code, Empty, Load, MenuItem, Note, PageHead, RowMenu, seriesClass } from '../ui/basic.tsx'
import { Check, Field, Input, Search, Select, Toolbar, useSearch } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { OutsideNote, OutsideTag } from '../ui/external.tsx'
import { ProjectField, ProjectFilter, useDefaultProject, useProjectScope } from '../ui/project.tsx'
import { SERVICE_STATUS, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

type Routing = NonNullable<Service['spec']['routing']>

export const ROUTING: Record<Routing, string> = { least_inflight: '最少在途请求', least_load: '最低负载', prefix: '按前缀' }

const ROUTING_HINT: Record<Routing, string> = {
  least_inflight: '选正在处理的请求最少的副本。',
  least_load: '按引擎的排队数和还没处理的 token 数选，适合长短请求混在一起的对话服务。',
  prefix: '开头相同的请求去同一个副本，算过的开头不用重算。适合多轮对话、对同一篇长文档反复提问。那个副本太忙时会换一个。',
}

/** 最近 1 小时的缓存命中率。没有数时，只有按前缀的服务才说明，因为要靠它看有没有用。 */
function cacheText(s: Service): string {
  if (typeof s.cacheHitRate === 'number') return `缓存命中 ${percent(s.cacheHitRate)}`
  return s.spec.routing === 'prefix' ? '最近 1 小时没有缓存命中的记录' : ''
}

const MAX_FALLBACK = 5

/** 权重换算成百分比；权重全为 0 时都是 0。 */
export function shares(weights: readonly number[]): number[] {
  const total = weights.reduce((a, b) => a + b, 0)
  return weights.map((w) => (total ? Math.round((w / total) * 100) : 0))
}

export function ServicesPage() {
  const services = useServices()
  const deployments = useDeployments().data ?? []
  const platform = useCan('platform.read') // 使用者看不到服务由哪些部署提供
  const currency = useCurrency()
  const { many, filter } = useProjectScope()
  const match = useSearch()
  const [open, setOpen] = useState<{ edit?: Service; price?: Service; code?: Service; create?: boolean }>({})
  const close = () => setOpen({})
  const colorOf = (name: string | undefined) => deployments.find((d) => d.name === name)?.color
  const remove = async (s: Service) => {
    const ok = await confirmDialog({
      title: `删除服务 ${s.name}？`,
      body: <p>调用方再用 <code>{s.name}</code> 会收到“找不到服务”。部署不受影响。</p>,
      confirm: '删除',
      danger: true,
    })
    if (ok) await act(() => api('delete', '/services/{name}', { path: { name: s.name } }), '已删除')
  }
  return (
    <>
      <PageHead title="服务" sub={<>调用方在 <code>model</code> 字段里填写服务名。{platform && '服务可以按权重把请求分给多个部署，用于灰度。'}</>}>
        {platform && <Btn kind="primary" icon={Plus} need="service.write" onClick={() => setOpen({ create: true })}>新建服务</Btn>}
      </PageHead>
      <Toolbar><Search label={platform ? '搜索服务名、部署' : '搜索服务名'} /><ProjectFilter /></Toolbar>
      <Load query={services}>
        {(items) => (
          <ListTable items={filter(items).filter((s) => match(s.name, ...[...s.spec.targets, ...(s.spec.fallback ?? [])].map((t) => t.external ?? t.deployment)))} unit="个服务" empty={items.length ? '没有符合条件的服务' : platform ? '还没有服务。新建部署时会顺带创建一个。' : '你的项目里还没有服务'} head={<tr><th>服务名</th>{many && <th>项目</th>}<th>类型</th>{platform && <th>分流到</th>}<th>状态</th>{platform && <><th className="num">请求/分钟</th><th className="num">P95 首 token</th></>}<th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(s) => {
              const share = shares(s.spec.targets.map((t) => t.weight))
              const price = priceText(s.spec.price, currency)
              return (
                <tr key={s.name}>
                  <td><code className="strong nowrap">{s.name}</code></td>
                  {many && <td className="small">{s.project}</td>}
                  <td><span className="tag">{kindLabel(s.kind)}</span>{s.vision && <span className="tag ml-1.5">能看图</span>}{s.external && <span className="ml-1.5"><OutsideTag /></span>}{price && <div className="small muted mt-1">{price}</div>}</td>
                  {platform && <td>
                    <div className="bars mb-1.5 w-44" aria-hidden>
                      {s.spec.targets.map((t, i) => <span key={targetKey(t)} className={seriesClass(colorOf(t.deployment))} style={{ width: `${share[i]}%` }} />)}
                    </div>
                    <div className="small">
                      {s.spec.targets.map((t, i) => (
                        <span key={targetKey(t)} className="nowrap mr-3"><TargetName target={t} /> <span className="muted">{share[i]}%</span></span>
                      ))}
                      {s.spec.targets.length === 0 && <span className="muted">没有目标</span>}
                    </div>
                    {s.spec.fallback && s.spec.fallback.length > 0 && <div className="small">备用：{s.spec.fallback.map((t, i) => <span key={targetKey(t)} className="nowrap">{i > 0 && '、'}<TargetName target={t} /></span>)}</div>}
                    <div className="small muted">负载均衡：{ROUTING[s.spec.routing ?? 'least_inflight']}{cacheText(s) && `，${cacheText(s)}`}</div>
                  </td>}
                  <td><Status info={SERVICE_STATUS[s.state]} />{platform && !s.spec.targets.every((t) => t.external) && <div className="small muted nowrap">{num(s.readyReplicas)} 个可用副本{s.sessions ? `，${num(s.sessions)} 个会话` : ''}</div>}{s.usingFallback && <div className="small">{s.usingFallback.busy ? '忙不过来，多出来的转给' : '正在用'}备用目标 <a className="nowrap" href={targetHref(s.usingFallback.target)}>{targetText(s.usingFallback.target)}</a>，<Ago at={s.usingFallback.since} />开始</div>}{s.overloadedSince && <div className="small">忙不过来，<Ago at={s.overloadedSince} />开始拒绝请求</div>}</td>
                  {platform && <><td className="num">{num(s.requestsPerMinute, 1)}</td><td className="num">{s.ttftP95 === undefined ? '—' : `${num(s.ttftP95)} ms`}</td></>}
                  <td className="actions">
                    <RowMenu name={s.name}>
                      {platform && <MenuItem need="service.write" onClick={() => setOpen({ edit: s })}>调整分流</MenuItem>}
                      {platform && <MenuItem need="service.write" onClick={() => setOpen({ price: s })}>单价</MenuItem>}
                      <MenuItem onClick={() => setOpen({ code: s })}>调用代码</MenuItem>
                      <MenuItem to={`${href('playground')}?service=${encodeURIComponent(s.name)}`}>体验</MenuItem>
                      {platform && <MenuItem danger need="service.write" onClick={() => remove(s)}>删除</MenuItem>}
                    </RowMenu>
                  </td>
                </tr>
              )
            }}
          </ListTable>
        )}
      </Load>
      {open.code && <SnippetDialog service={open.code} onClose={close} />}
      {open.price && <PriceDialog service={open.price} onClose={close} />}
      {(open.create || open.edit) && <ServiceDialog service={open.edit} deployments={deployments} onClose={close} />}
    </>
  )
}

function TargetName({ target: t }: { target: Target }) {
  if (t.external) return <>外部 <a href={href('settings', 'external')}>{t.external}</a> · {t.model}</>
  return <><a href={href('deployments', t.deployment ?? '')}>{t.deployment}</a>{t.adapter && ` · ${t.adapter}`}</>
}

export function SnippetDialog({ service, onClose }: { service: Service; onClose: () => void }) {
  const gateway = useGatewayUrl()
  const input = { image: service.vision }
  return (
    <Modal title={<>调用 <code>{service.name}</code></>} size="lg" onClose={onClose}>
      <p className="hint">把 YAIHUB_KEY 换成你的 API 密钥，没有就到<a href={href('my-keys')}>我的密钥</a>里建一把。网关使用内部 CA 签发的证书时，调用方要先信任这份 CA。</p>
      <OutsideNote service={service} />
      <h3 className="subhead">curl</h3><div className="mt"><Code text={curlFor(gateway, service.name, service.kind, input)} /></div>
      <h3 className="subhead">Python</h3><div className="mt"><Code text={pythonFor(gateway, service.name, service.kind, input)} /></div>
      <ModalFoot><Btn onClick={onClose}>关闭</Btn></ModalFoot>
    </Modal>
  )
}

/** 单价：用来算内部成本，都空着就不算。 */
function PriceDialog({ service, onClose }: { service: Service; onClose: () => void }) {
  const currency = useCurrency()
  const [form, setForm] = useState(() => toPriceForm(service.spec.price))
  const price = service.spec.price
  const tokens = service.kind !== 'image' || Boolean(price?.input || price?.cachedInput || price?.output)
  const image = service.kind === 'image' || Boolean(price?.image)
  const input = (key: keyof PriceForm, label: string, placeholder = '不算', hint?: string) => (
    <Field label={`${label}（${currency}）`} hint={hint}><Input type="number" min={0} max={100_000} step="any" placeholder={placeholder} value={form[key]} onChange={(e) => setForm({ ...form, [key]: e.target.value })} /></Field>
  )
  const save = async () => {
    const body = { name: service.name, version: service.version, project: service.project, spec: { ...service.spec, price: fromPriceForm(form) } }
    if (await act(() => api('put', '/services/{name}', { path: { name: service.name }, body }), '单价已保存，几秒内生效', () => { refreshAll(); onClose() })) onClose()
  }
  return (
    <Modal title={<>单价：<code>{service.name}</code></>} onClose={onClose}>
      <p className="hint">用来在用量里算内部成本，也能按成本定额度。每个请求按当时的单价算好存下，改了只影响以后的。都空着就不算成本。</p>
      <div className="grid2">
        {tokens && input('input', '每百万输入 token')}
        {tokens && input('cachedInput', '每百万命中缓存的输入 token', form.input || '和输入一样')}
        {tokens && input('output', '每百万输出 token')}
        {image && input('image', '每张图片')}
      </div>
      {(service.kind === 'asr' || service.kind === 'tts') && <Note>语音服务要引擎报告了 token 数，才算得出成本。在用量里看得到它有没有 token 数。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="service.write" onClick={save}>保存</Btn></ModalFoot>
    </Modal>
  )
}

export function ServiceDialog({ service, deployments, onClose }: { service?: Service; deployments: readonly Deployment[]; onClose: () => void }) {
  const [name, setName] = useState(service?.name ?? '')
  const [weights, setWeights] = useState<Record<string, number>>(() =>
    Object.fromEntries((service?.spec.targets ?? []).map((t) => [targetKey(t), t.weight])))
  const [routing, setRouting] = useState<Routing>(service?.spec.routing ?? 'least_inflight')
  const fallback = useDefaultProject()
  const [picked, setProject] = useState(service?.project)
  const project = picked ?? fallback
  const [stream, setStream] = useState(service?.spec.streamIdleTimeout ?? '')
  const [timeout, setTimeoutText] = useState(service?.spec.requestTimeout ?? '')
  const [queue, setQueue] = useState(String(service?.spec.maxQueue ?? ''))
  const [wait, setWait] = useState(service?.spec.queueTimeout ?? '')
  const editable = useCan('service.write')
  const externals = useExternals().data ?? []
  const [busy, setBusy] = useState<boolean>() // 没有动过时，每个外部模型保持原来的
  // 服务只能指向本项目的部署，和放行了本项目的外部来源；已在分流里但已被删除的也要列出来，方便移除
  const targets = new Map<string, Target>()
  for (const d of deployments.filter((x) => !x.project || x.project === project)) {
    targets.set(d.name, { deployment: d.name })
    for (const a of d.spec.adapters ?? []) targets.set(targetKey({ deployment: d.name, adapter: a.name }), { deployment: d.name, adapter: a.name })
  }
  for (const p of externals.filter((x) => x.spec.projects?.includes(project))) {
    for (const model of p.spec.models) targets.set(targetKey({ external: p.name, model }), { external: p.name, model })
  }
  for (const { weight: _, ...t } of [...(service?.spec.targets ?? []), ...(service?.spec.fallback ?? []).map((x) => ({ ...x, weight: 0 }))]) targets.set(targetKey(t), t)
  // 外部模型可能有很多，加进来的才列出一行
  const names = [...targets.keys()].filter((n) => !targets.get(n)?.external || weights[n] !== undefined)
  const outside = [...targets.keys()].filter((n) => targets.get(n)?.external && weights[n] === undefined)
  const deploymentOf = (key: string) => deployments.find((d) => d.name === targets.get(key)?.deployment)
  const share = shares(names.map((n) => weights[n] ?? 0))
  const chosen = names.filter((n) => (weights[n] ?? 0) > 0)
  const kinds = new Set(chosen.map((n) => deploymentOf(n)?.kind).filter(Boolean))
  const [order, setOrder] = useState(() => (service?.spec.fallback ?? []).map(targetKey))
  const backups = order.filter((n) => !chosen.includes(n)) // 分到了流量的就不再是备用
  const spare = [...targets.keys()].filter((n) => !chosen.includes(n) && !backups.includes(n))
  const unlike = backups.filter((n) => kinds.size === 1 && deploymentOf(n)?.kind && !kinds.has(deploymentOf(n)?.kind))
  const sent = [...chosen, ...backups].flatMap((n) => { const t = targets.get(n); return t?.external ? [t] : [] })
  const target = (n: string): Target => {
    const t = targets.get(n) ?? {}
    return t.external && busy !== undefined ? { ...t, onOverload: busy || undefined } : t
  }
  const save = async () => {
    const body = {
      name,
      version: service?.version,
      project: project || undefined,
      spec: {
        ...service?.spec,
        targets: chosen.map((n) => ({ ...target(n), weight: weights[n] ?? 0 })),
        fallback: backups.length ? backups.map(target) : undefined,
        routing,
        streamIdleTimeout: stream.trim() || undefined,
        requestTimeout: timeout.trim() || undefined,
        maxQueue: queue.trim() === '' ? undefined : Math.max(0, Math.floor(Number(queue) || 0)),
        queueTimeout: wait.trim() || undefined,
      },
    }
    const ok = await act(
      () => service ? api('put', '/services/{name}', { path: { name: service.name }, body }) : api('post', '/services', { body }),
      service ? '已保存，几秒内生效' : `已创建服务 ${name}`,
      () => { refreshAll(); onClose() },
    )
    if (ok) onClose()
  }
  return (
    <Modal title={service ? <>调整分流：<code>{service.name}</code></> : '新建服务'} onClose={onClose}>
      <p className="hint">权重自动换算为百分比。保存后网关几秒内生效，不重启任何副本。</p>
      {!service && <Field label="服务名"><Input value={name} onChange={(e) => setName(e.target.value)} placeholder="qwen4" /></Field>}
      {!service && <ProjectField value={project} onChange={setProject} />}
      <div className="mt">
        {names.map((n, i) => (
          <div className="weight-row" key={n}>
            <span className="row tight"><i className={`swatch ${seriesClass(deploymentOf(n)?.color)}`} /><span >{n}</span></span>
            <input type="range" min={0} max={Math.max(100, ...Object.values(weights))} aria-label={`${n} 的权重`} value={weights[n] ?? 0} onChange={(e) => setWeights({ ...weights, [n]: Number(e.target.value) })} />
            <span className="num small">{share[i]}%</span>
          </div>
        ))}
        {names.length === 0 && <Empty>还没有部署可选</Empty>}
      </div>
      {outside.length > 0 && <Select aria-label="加一个外部模型" className="mt-2" value="" onChange={(e) => e.target.value && setWeights({ ...weights, [e.target.value]: 0 })}><option value="">加一个外部模型…</option>{outside.map((n) => <option key={n} value={n}>{n}</option>)}</Select>}
      {kinds.size > 1 && <Note status={WARN}>选中的部署类型不同（{[...kinds].map(kindLabel).join('、')}），同一个请求可能有的能处理、有的不能。</Note>}
      <h3 className="subhead">备用目标</h3>
      <p className="hint">分流的目标都用不了时，请求按顺序试这些；恢复以后马上转回来。响应头 <code>X-Yaihub-Target</code> 写着由谁处理。</p>
      {backups.length > 0 && (
        <ol aria-label="备用目标" className="mt-1">
          {backups.map((n, i) => (
            <li key={n} className="flex items-center gap-2 border-b py-1.5">
              <span className="num small muted w-4">{i + 1}</span><i className={`swatch ${seriesClass(deploymentOf(n)?.color)}`} /><span className="min-w-0 flex-1 truncate" title={n}>{n}</span>
              {i > 0 && <Btn small kind="ghost" icon={ArrowUp} aria-label={`把 ${n} 往前移`} onClick={() => setOrder(backups.with(i, backups[i - 1] ?? n).with(i - 1, n))}>前移</Btn>}
              <Btn small kind="ghost danger" icon={X} aria-label={`移除备用目标 ${n}`} onClick={() => setOrder(backups.filter((x) => x !== n))}>移除</Btn>
            </li>
          ))}
        </ol>
      )}
      {spare.length > 0 && backups.length < MAX_FALLBACK && <Select aria-label="加一个备用目标" className="mt-2" value="" onChange={(e) => e.target.value && setOrder([...backups, e.target.value])}><option value="">加一个备用目标…</option>{spare.map((n) => <option key={n} value={n}>{n}</option>)}</Select>}
      {unlike.length > 0 && <Note status={WARN}>{unlike.join('、')} 的类型和分流的部署不同。它处理不了的请求会跳过它。</Note>}
      {sent.length > 0 && (
        <>
          <Note status={WARN}>请求的内容会发到公司外面：{[...new Set(sent.map((t) => t.external))].join('、')}。</Note>
          {sent.length < chosen.length + backups.length && (
            <>
              <Check checked={busy ?? sent.every((t) => t.onOverload)} onChange={setBusy}>自己的部署只是忙不过来时，也发到外部</Check>
              <p className="hint">不选时，自己的部署一忙，就一个请求也不往外发，在这里排队或返回现在忙；坏了才由外部接下。</p>
            </>
          )}
        </>
      )}
      <Field label="负载均衡" hint={ROUTING_HINT[routing]}>
        <Select value={routing} onChange={(e) => setRouting(e.target.value as Routing)}>{(Object.keys(ROUTING) as Routing[]).map((k) => <option key={k} value={k}>{ROUTING[k]}</option>)}</Select>
      </Field>
      <details className="mt" open={Boolean(queue || wait || stream || timeout)}><summary>排队和超时</summary>
        <p className="hint">部署设了“每个副本同时处理几个请求”才会排队。排不上的先去备用目标，没有就马上返回现在忙。</p>
        <div className="grid2">
          <Field label="最多几个在排队" hint="0 表示不排队。"><Input type="number" min={0} value={queue} onChange={(e) => setQueue(e.target.value)} placeholder="和能同时处理的一样多" /></Field>
          <Field label="最多排多久"><Input value={wait} onChange={(e) => setWait(e.target.value)} placeholder="10s" /></Field>
          <Field label="流式空闲超时"><Input value={stream} onChange={(e) => setStream(e.target.value)} placeholder="5m" /></Field>
          <Field label="请求总超时"><Input value={timeout} onChange={(e) => setTimeoutText(e.target.value)} placeholder="30m" /></Field>
        </div>
      </details>
      <ModalFoot>
        <Btn kind="ghost" onClick={onClose}>取消</Btn>
        <Btn kind="primary" disabled={!editable || chosen.length === 0 || !NAME_RULE.test(name)} onClick={save}>{service ? '保存' : '创建'}</Btn>
      </ModalFoot>
    </Modal>
  )
}
