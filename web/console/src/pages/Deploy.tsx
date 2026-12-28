// SPDX-License-Identifier: Apache-2.0
// 推荐部署：选模型或粘贴命令，看按现有机器算出的几档配置，点一下就部署。
import { Rocket, Settings2 } from 'lucide-react'
import { useMemo, useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, usePresets, useSecrets, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { DeploymentInput, LaunchSibling, Recommendation, RecommendOption } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { readCommand, saveDraft } from '../lib/draft.ts'
import { bytes, gib, num, sourceLabel } from '../lib/format.ts'
import { customHref, deployHref, modelFrom } from '../lib/hub.ts'
import { pickOption, unconfirmed } from '../lib/launch.ts'
import { can, useUser } from '../lib/permissions.ts'
import { go, href, setQuery } from '../lib/router.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { Btn, Callout, Empty, LinkBtn, Load, Note, PageHead, Panel, Segmented, Spinner } from '../ui/basic.tsx'
import { createDeployment } from '../ui/deployments.tsx'
import { Check, Field, Input, Select } from '../ui/form.tsx'
import { LaunchPanel } from '../ui/LaunchPanel.tsx'
import { presetsFor } from '../lib/params.ts'
import { PresetOptions } from '../ui/ParamForm.tsx'
import { ProjectField, useDefaultProject } from '../ui/project.tsx'
import { WARN } from '../ui/status.tsx'
import { HintsView, PreviewPanel } from './DeploymentForm.tsx'

export function DeployPage({ query }: { query: URLSearchParams }) {
  const { role } = useUser()
  const ref = modelFrom(query)
  if (!can(role, 'deployment.write')) return <PageHead title="没有权限" sub="部署模型需要运维或管理员角色。" />
  const id = query.get('command')
  if (id) {
    const command = readCommand(id)
    const from = query.get('source')
    const source = from === 'modelscope' || from === 'huggingface' ? from : undefined
    return command ? <Recommend key={id} command={command} source={source} />
      : <PageHead crumb={{ to: href('hub'), text: '模型广场' }} title="命令没有了" sub={<>粘贴的命令可能带着密钥，所以刷新后不保留。<a href={href('hub')}>回到模型广场重新粘贴</a></>} />
  }
  if (!ref) return <PageHead crumb={{ to: href('hub'), text: '模型广场' }} title="没有选模型" sub={<a href={href('hub')}>去模型广场选一个</a>} />
  return <Recommend key={`${ref.source}/${ref.id}/${ref.revision ?? ''}`} model={ref} />
}

type Ref = NonNullable<ReturnType<typeof modelFrom>>
type Counts = { replicas: string; devices: string; nodes: string }
/** 留空是“自动”，不发给服务端。 */
const whole = (value: string) => (value.trim() === '' ? undefined : Math.max(1, Math.floor(Number(value))))

function Recommend({ model, command, source }: { model?: Ref; command?: string; source?: 'huggingface' | 'modelscope' }) {
  const secrets = (useSecrets().data ?? []).filter((s) => s.type === 'token')
  const services = useServices().data ?? []
  const deployments = useDeployments().data ?? []
  const [chosenPreset, setPreset] = useState('general')
  const [token, setToken] = useState('')
  const [picked, setPicked] = useState<RecommendOption['tier']>()
  const [trust, setTrust] = useState(false)
  const [confirmed, setConfirmed] = useState<readonly string[]>([])
  const [features, setFeatures] = useState<Record<string, boolean>>({})
  const [useImage, setUseImage] = useState<boolean>()
  const [counts, setCounts] = useState<Counts>({ replicas: '', devices: '', nodes: '' })
  const settled = useDebounced(counts)
  const [typedName, setName] = useState<string>()
  const [service, setService] = useState<string>()
  const [chosenProject, setProject] = useState('')
  const fallback = useDefaultProject()
  const project = chosenProject || fallback
  const presets = presetsFor(usePresets().data ?? [], project)
  // 换到别的项目后，原来项目里存的预设就不能用了
  const preset = presets.some((p) => p.name === chosenPreset) ? chosenPreset : 'general'
  const body = {
    ...(command ? { command, model: source || token ? { source: source ?? 'huggingface', id: '', tokenSecret: token || undefined } : undefined } : model ? { model: { ...model, tokenSecret: token || undefined } } : {}),
    preset, project: project || undefined, useImage, features: Object.keys(features).length ? features : undefined,
    replicas: whole(settled.replicas), devices: whole(settled.devices), nodes: whole(settled.nodes),
  }
  const query = useQuery(`recommend/${JSON.stringify(body)}`, () => api('post', '/deployments/recommend', { body }), 0)
  // 重新算的时候先留着上一次的结果，避免闪
  const [last, setLast] = useState<Recommendation>()
  if (query.data && query.data !== last) setLast(query.data)
  const stale = (!query.data && !query.error) || settled !== counts
  const data = query.data ?? (query.error ? undefined : last)

  const option = pickOption(data, picked)
  const name = typedName ?? option?.input.name ?? ''
  const serviceName = service ?? (data?.service || name)
  const remote = Boolean(data?.remoteCode || data?.model.remoteCode)
  const input = useMemo((): DeploymentInput | null => (option ? { ...option.input, name, project: project || option.input.project, spec: { ...option.input.spec, trustRemoteCode: (trust && remote) || undefined } } : null), [option, name, project, trust, remote])
  const missing = unconfirmed(data, trust, confirmed)
  const problem = !NAME_RULE.test(name)
    ? '部署名只能用小写字母、数字、点和短横线，且以字母或数字开头和结尾。'
    : deployments.some((d) => d.name === name) ? `部署名 ${name} 已被占用，请换一个。` : undefined
  const ref: Ref | undefined = model ?? data?.ref
  const customize = () => ref && go(customHref(ref, input ? { draft: saveDraft({ input, preset, service: serviceName }) } : {}))
  const online = ref?.source === 'huggingface' || ref?.source === 'modelscope'
  return (
    <>
      <PageHead crumb={{ to: href('hub'), text: '模型广场' }} title={ref ? `部署 ${ref.id}` : '按命令部署'} sub="按每张卡现在剩余的显存算出几档配置。选一档就能部署，也可以带着它去自定义。">
        <Btn icon={Settings2} disabled={!ref} onClick={customize}>自定义</Btn>
      </PageHead>
      <div className="form-page">
        <div className="flex min-w-0 flex-col gap-4">
          <Panel title="模型" note={ref && sourceLabel(ref.source)}>
            {command && online && (
              <div className="row mb-3"><span className="muted small">从哪里下载</span><Segmented label="从哪里下载" value={ref.source} options={[['huggingface', 'Hugging Face'], ['modelscope', 'ModelScope']]} onChange={(v) => setQuery({ source: v }, true)} /></div>
            )}
            {data ? <HintsView hints={data.model} perReplica={undefined} onUse={() => undefined} /> : query.error ? null : <span className="row"><Spinner />正在读取模型信息…</span>}
            {remote && !data?.trust?.length && <Trust checked={trust} onChange={setTrust} />}
            {secrets.length > 0 && online && (
              <details className="mt"><summary>私有或需要授权的模型</summary>
                <Field label="访问令牌"><Select value={token} onChange={(e) => setToken(e.target.value)}><option value="">用默认配置</option>{secrets.map((s) => <option key={s.name}>{s.name}</option>)}</Select></Field>
              </details>
            )}
          </Panel>
          {data?.model.type !== 'image' && (
            <Panel title="用来做什么" note="决定上下文长度和侧重，之后都能改">
              {presets.length > 0 ? <PresetOptions presets={presets} value={preset} onChange={setPreset} /> : <Spinner />}
            </Panel>
          )}
          {data && <LaunchPanel result={data} changes={option?.changes} stale={stale} onImage={setUseImage} onFeature={(k, on) => setFeatures({ ...features, [k]: on })} />}
          <Panel title="推荐配置" note="估算，未经压测" actions={stale ? <Spinner /> : undefined}>
            {data?.model.type !== 'image' && <CountFields value={counts} option={option} onChange={setCounts} />}
            <Load query={{ ...query, data }}>
              {(r) => <Options result={r} option={option} stale={stale} onPick={setPicked} onCustom={customize} />}
            </Load>
          </Panel>
        </div>
        <div className="sticky-side">
          {option && (
            <div className="flex flex-col gap-4">
              <Panel title="名字">
                <Field label="部署名"><Input value={name} onChange={(e) => setName(e.target.value)} /></Field>
                <Field label="服务名" hint={<>调用方在 <code>model</code> 字段里填这个名字。留空则不创建服务。</>}><Input value={serviceName} onChange={(e) => setService(e.target.value)} /></Field>
                <ProjectField value={project} onChange={setProject} />
                {data?.trust?.length ? <Trust checked={trust} onChange={setTrust} reasons={data.trust} /> : null}
                {data?.confirm?.map((text) => <Check key={text} checked={confirmed.includes(text)} onChange={(on) => setConfirmed(on ? [...confirmed, text] : confirmed.filter((x) => x !== text))}>我知道：{text}</Check>)}
                {(problem ?? missing) && <p className="hint">{problem ?? missing}</p>}
                <div className="mt"><Btn kind="primary" icon={Rocket} className="w-full" disabled={!input || Boolean(problem ?? missing) || stale} onClick={() => input && createDeployment(input, serviceName.trim(), services)}>部署</Btn></div>
              </Panel>
              <PreviewPanel input={problem ? null : input} editing={false}>{null}</PreviewPanel>
            </div>
          )}
        </div>
      </div>
    </>
  )
}

/** 仓库自带的代码、会加载别的代码的参数，用同一个勾选框。 */
const Trust = ({ checked, onChange, reasons }: { checked: boolean; onChange: (on: boolean) => void; reasons?: readonly string[] }) => (
  <Check checked={checked} onChange={onChange}>
    我信任这个仓库，允许运行里面的代码（trust_remote_code）
    {reasons?.map((text) => <span key={text} className="block small muted">{text}</span>)}
  </Check>
)

/** 只有这三个数要用户定，都有默认值，改了就重新算。 */
function CountFields({ value, option, onChange }: { value: Counts; option?: RecommendOption; onChange: (next: Counts) => void }) {
  const { layout, memoryBudget } = option?.input.spec.resources ?? {}
  const auto: Counts = {
    replicas: '1',
    devices: !option ? '自动' : memoryBudget ? '自动（共享一张）' : `自动（${(layout?.tp ?? 1) * (layout?.pp ?? 1) * (layout?.dp ?? 1)}）`,
    nodes: option ? `自动（${option.placement.members?.length || 1}）` : '自动',
  }
  const field = (key: keyof Counts, label: string) => (
    <Field label={label}><Input type="number" min={1} placeholder={auto[key]} value={value[key]} onChange={(e) => onChange({ ...value, [key]: e.target.value })} /></Field>
  )
  return <div className="grid3 mb-4">{field('replicas', '副本数')}{field('devices', '每个副本几张卡')}{field('nodes', '分到几台机器')}</div>
}

const fits = (s: LaunchSibling) => s.fit.state === 'card' || s.fit.state === 'cards'
const siblingText = (s: LaunchSibling) => [s.precision, s.memoryBytes ? `至少 ${bytes(s.memoryBytes)} 显存` : '', s.fit.text].filter(Boolean).join('，')

function Options({ result: r, option, stale, onPick, onCustom }: {
  result: Recommendation
  option?: RecommendOption
  stale: boolean
  onPick: (tier: RecommendOption['tier']) => void
  onCustom: () => void
}) {
  const move = (id: string) => deployHref({ source: r.ref.source, id })
  const smaller = (r.siblings ?? []).filter(fits)
  const advised = r.options.length > 0 ? r.siblings?.find((s) => s.recommended) : undefined
  return (
    <div style={{ opacity: stale ? 0.55 : 1 }} aria-busy={stale}>
      {r.problem && (
        <Callout tone="warn" title="给不出推荐">
          <p>{r.problem}</p>
          {smaller.length > 0 && (
            <>
              <h4>同一个模型，这些精度放得下</h4>
              {smaller.map((s) => (
                <div className="item" key={s.id}><span>{s.id} <span className="muted small">{siblingText(s)}{s.recommended && '，官方推荐'}</span></span><LinkBtn small to={move(s.id)}>换成这个</LinkBtn></div>
              ))}
            </>
          )}
          {r.alternatives.length > 0 && (
            <>
              <h4>同系列里放得下的</h4>
              {r.alternatives.map((m) => (
                <div className="item" key={m.id}><span>{m.id} <span className="muted small">{bytes(m.sizeBytes)}</span></span><LinkBtn small to={deployHref(m)}>换成这个</LinkBtn></div>
              ))}
            </>
          )}
          <div className="row mt"><LinkBtn small to={href('nodes')}>查看哪些卡被占用</LinkBtn><Btn small onClick={onCustom}>仍然自定义部署</Btn></div>
        </Callout>
      )}
      {r.options.length > 0 && (
        <div className="options" role="group" aria-label="推荐配置">
          {r.options.map((o) => <OptionCard key={o.tier} option={o} best={o === pickOption(r)} chosen={o.tier === option?.tier} onPick={() => onPick(o.tier)} />)}
        </div>
      )}
      {r.options.length === 0 && !r.problem && <Empty>没有可推荐的配置</Empty>}
      {option?.reasons.map((text) => <Note key={text}>{text}</Note>)}
      {advised && <Note>官方推荐的是 {advised.id}（{siblingText(advised)}）。<a href={move(advised.id)}>换成它</a></Note>}
      {r.notes.map((text) => <Note key={text} status={WARN}>{text}</Note>)}
      {r.options.length > 0 && <p className="hint">引擎 {r.engine} {r.engineVersion}。{r.model.type === 'image' ? '一个副本一次只画一个请求的图，其他请求排队；要更快就多开副本。' : '并发按每个请求都用满上下文估算，实际请求短，能同时处理的更多。'}</p>}
    </div>
  )
}

function OptionCard({ option: o, best, chosen, onPick }: { option: RecommendOption; best: boolean; chosen: boolean; onPick: () => void }) {
  const members = o.placement.members ?? []
  const cards = members.reduce((n, m) => n + m.devices.length, 0) || o.placement.devices.length
  const facts = [
    ['放在', members.length > 1 ? `${members.map((m) => m.node).join('、')}，各 ${members[0]?.devices.length} 张` : `${o.placement.node} 卡 ${o.placement.devices.join('、')}`],
    ['显存', `${gib(o.memoryBytes)}${cards > 1 ? ` × ${cards} 张` : ''}${o.input.spec.resources?.memoryBudget ? '（共享）' : '（整卡）'}`],
    ...(o.contextLength ? [['上下文', `${num(o.contextLength)} token`]] : []),
    ...(o.concurrency ? [['估算并发', num(o.concurrency, 1)]] : []),
  ]
  return (
    <button type="button" className="option" aria-pressed={chosen} onClick={onPick}>
      <b>{o.title}{best && ' · 推荐'}</b>
      {facts.map(([k, v]) => <span key={k} className="mt-1 flex justify-between gap-3"><span>{k}</span><span className="text-right text-foreground">{v}</span></span>)}
    </button>
  )
}
