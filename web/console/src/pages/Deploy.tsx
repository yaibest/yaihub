// SPDX-License-Identifier: Apache-2.0
// 推荐部署：选用途，看按现有机器算出的几档配置，点一下就部署。
import { Rocket, Settings2 } from 'lucide-react'
import { useMemo, useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, usePresets, useSecrets, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { DeploymentInput, Recommendation, RecommendOption } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { saveDraft } from '../lib/draft.ts'
import { bytes, gib, num, sourceLabel } from '../lib/format.ts'
import { customHref, deployHref, modelFrom } from '../lib/hub.ts'
import { can, useUser } from '../lib/permissions.ts'
import { go, href } from '../lib/router.ts'
import { Btn, Callout, Empty, LinkBtn, Load, Note, PageHead, Panel, Spinner } from '../ui/basic.tsx'
import { createDeployment } from '../ui/deployments.tsx'
import { Check, Field, Input, Select } from '../ui/form.tsx'
import { presetsFor } from '../lib/params.ts'
import { PresetOptions } from '../ui/ParamForm.tsx'
import { ProjectField, useDefaultProject } from '../ui/project.tsx'
import { WARN } from '../ui/status.tsx'
import { HintsView, PreviewPanel } from './DeploymentForm.tsx'

export function DeployPage({ query }: { query: URLSearchParams }) {
  const { role } = useUser()
  const ref = modelFrom(query)
  if (!can(role, 'deployment.write')) return <PageHead title="没有权限" sub="部署模型需要运维或管理员角色。" />
  if (!ref) return <PageHead crumb={{ to: href('hub'), text: '模型广场' }} title="没有选模型" sub={<a href={href('hub')}>去模型广场选一个</a>} />
  return <Recommend model={ref} />
}

function Recommend({ model }: { model: NonNullable<ReturnType<typeof modelFrom>> }) {
  const secrets = (useSecrets().data ?? []).filter((s) => s.type === 'token')
  const services = useServices().data ?? []
  const deployments = useDeployments().data ?? []
  const [chosenPreset, setPreset] = useState('general')
  const [token, setToken] = useState('')
  const [picked, setPicked] = useState<RecommendOption['tier']>('balanced')
  const [trust, setTrust] = useState(false)
  const [typedName, setName] = useState<string>()
  const [service, setService] = useState<string>()
  const [chosenProject, setProject] = useState('')
  const fallback = useDefaultProject()
  const project = chosenProject || fallback
  const presets = presetsFor(usePresets().data ?? [], project)
  // 换到别的项目后，原来项目里存的预设就不能用了
  const preset = presets.some((p) => p.name === chosenPreset) ? chosenPreset : 'general'
  const body = { model: { ...model, tokenSecret: token || undefined }, preset, project: project || undefined }
  const query = useQuery(`recommend/${JSON.stringify(body)}`, () => api('post', '/deployments/recommend', { body }), 0)
  // 换用途时先留着上一次的结果，避免闪
  const [last, setLast] = useState<Recommendation>()
  if (query.data && query.data !== last) setLast(query.data)
  const stale = !query.data && !query.error
  const data = query.data ?? (query.error ? undefined : last)

  const option = data?.options.find((o) => o.tier === picked) ?? data?.options.find((o) => o.tier === 'balanced') ?? data?.options[0]
  const name = typedName ?? option?.input.name ?? ''
  const serviceName = service ?? name
  const input = useMemo((): DeploymentInput | null => (option ? { ...option.input, name, project: project || option.input.project, spec: { ...option.input.spec, trustRemoteCode: trust || undefined } } : null), [option, name, project, trust])
  const problem = !NAME_RULE.test(name)
    ? '部署名只能用小写字母、数字、点和短横线，且以字母或数字开头和结尾。'
    : deployments.some((d) => d.name === name) ? `部署名 ${name} 已被占用，请换一个。` : undefined
  const customize = () => go(customHref(model, input ? { draft: saveDraft({ input, preset, service: serviceName }) } : {}))

  return (
    <>
      <PageHead crumb={{ to: href('hub'), text: '模型广场' }} title={`部署 ${model.id}`} sub="按每张卡现在剩余的显存算出几档配置。选一档就能部署，也可以带着它去自定义。">
        <Btn icon={Settings2} onClick={customize}>自定义</Btn>
      </PageHead>
      <div className="form-page">
        <div className="flex min-w-0 flex-col gap-4">
          <Panel title="模型" note={sourceLabel(model.source)}>
            {data ? <HintsView hints={data.model} perReplica={undefined} onUse={() => undefined} /> : query.error ? null : <span className="row"><Spinner />正在读取模型信息…</span>}
            {data?.model.remoteCode && <Check checked={trust} onChange={setTrust}>我信任这个仓库，允许运行里面的代码（trust_remote_code）</Check>}
            {secrets.length > 0 && (model.source === 'huggingface' || model.source === 'modelscope') && (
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
          <Panel title="推荐配置" note="估算，未经压测" actions={stale ? <Spinner /> : undefined}>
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
                {problem && <p className="hint">{problem}</p>}
                <div className="mt"><Btn kind="primary" icon={Rocket} className="w-full" disabled={!input || Boolean(problem) || stale} onClick={() => input && createDeployment(input, serviceName.trim(), services)}>部署</Btn></div>
              </Panel>
              <PreviewPanel input={problem ? null : input} editing={false}>{null}</PreviewPanel>
            </div>
          )}
        </div>
      </div>
    </>
  )
}

function Options({ result: r, option, stale, onPick, onCustom }: {
  result: Recommendation
  option?: RecommendOption
  stale: boolean
  onPick: (tier: RecommendOption['tier']) => void
  onCustom: () => void
}) {
  return (
    <div style={{ opacity: stale ? 0.55 : 1 }} aria-busy={stale}>
      {r.problem && (
        <Callout tone="warn" title="给不出推荐">
          <p>{r.problem}</p>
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
          {r.options.map((o) => <OptionCard key={o.tier} option={o} chosen={o.tier === option?.tier} onPick={() => onPick(o.tier)} />)}
        </div>
      )}
      {r.options.length === 0 && !r.problem && <Empty>没有可推荐的配置</Empty>}
      {option?.reasons.map((text) => <Note key={text}>{text}</Note>)}
      {r.notes.map((text) => <Note key={text} status={WARN}>{text}</Note>)}
      {r.options.length > 0 && <p className="hint">引擎 {r.engine} {r.engineVersion}。{r.model.type === 'image' ? '一个副本一次只画一个请求的图，其他请求排队；要更快就多开副本。' : '并发按每个请求都用满上下文估算，实际请求短，能同时处理的更多。'}</p>}
    </div>
  )
}

function OptionCard({ option: o, chosen, onPick }: { option: RecommendOption; chosen: boolean; onPick: () => void }) {
  const cards = o.placement.members?.reduce((n, m) => n + m.devices.length, 0) || o.placement.devices.length
  const facts = [
    ['放在', `${o.placement.node} 卡 ${o.placement.devices.join('、')}`],
    ['显存', `${gib(o.memoryBytes)}${cards > 1 ? ` × ${cards} 张` : ''}${o.input.spec.resources?.memoryBudget ? '（共享）' : '（整卡）'}`],
    ...(o.contextLength ? [['上下文', `${num(o.contextLength)} token`]] : []),
    ...(o.concurrency ? [['估算并发', num(o.concurrency, 1)]] : []),
  ]
  return (
    <button type="button" className="option" aria-pressed={chosen} onClick={onPick}>
      <b>{o.title}{o.tier === 'balanced' && ' · 推荐'}</b>
      {facts.map(([k, v]) => <span key={k} className="mt-1 flex justify-between gap-3"><span>{k}</span><span className="text-right text-foreground">{v}</span></span>)}
    </button>
  )
}
