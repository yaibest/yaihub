// SPDX-License-Identifier: Apache-2.0
// 新建和编辑部署。识别结果只做提示，任何情况下都不拦截部署。
import { X } from 'lucide-react'
import { useMemo, useState, type FormEvent, type ReactNode } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, useEngines, useEngineVersions, useNodes, usePresets, useSecrets, useServices } from '../api/hooks.ts'
import { useFreshQuery, useQuery, type Query } from '../api/query.ts'
import type { Adapter, Deployment, DeploymentInput, DeploymentPreview, Engine, Level, ModelHints, PlacementPreview, Service } from '../api/types.ts'
import { defaultName, EMPTY_FORM, formLayout, freeName, fromDeployment, NAME_RULE, toInput, type DeploymentForm } from '../lib/deploymentForm.ts'
import { readDraft } from '../lib/draft.ts'
import { bytes, kindLabel, sourceLabel } from '../lib/format.ts'
import { autoscaleProblem, type AutoscaleForm } from '../lib/autoscale.ts'
import { crossNodeHint, devicesPerReplica } from '../lib/layout.ts'
import { deployHref, modelFrom } from '../lib/hub.ts'
import { keyTitle, switchEngine } from '../lib/params.ts'
import { useCan } from '../lib/permissions.ts'
import { go, href } from '../lib/router.ts'
import { badPair, fromLines, toLines } from '../lib/text.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { AUTOSCALE_MODES, AutoscaleFields } from '../ui/autoscale.tsx'
import { Btn, Callout, Code, Empty, Load, Note, PageHead, Panel, Segmented, Spinner } from '../ui/basic.tsx'
import { Check, Field, Input, Select, Textarea } from '../ui/form.tsx'
import { act, saveDeployment } from '../ui/dialog.tsx'
import { createDeployment } from '../ui/deployments.tsx'
import { ParamForm, PresetPicker } from '../ui/ParamForm.tsx'
import { ProjectField, useDefaultProject } from '../ui/project.tsx'
import { LEVEL_STATUS, WARN } from '../ui/status.tsx'

const SOURCES = [['huggingface', 'Hugging Face'], ['modelscope', 'ModelScope'], ['local', '本地路径']] as const

export function DeploymentFormPage({ name, query }: { name?: string; query?: URLSearchParams }) {
  const engines = useEngines()
  const allowed = useCan('deployment.write')
  if (!allowed) return <PageHead title="没有权限" sub="新建和编辑部署需要运维或管理员角色。" />
  return (
    <Load query={engines}>
      {(list) => {
        if (name) return <Edit name={name} engines={list} />
        const from = query?.get('from')
        return from ? <Copy name={from} revision={Number(query?.get('revision')) || undefined} engines={list} /> : <Editor engines={list} seed={query && seedFrom(query)} />
      }}
    </Load>
  )
}

function Edit({ name, engines }: { name: string; engines: readonly Engine[] }) {
  const { query, generation, reload } = useFreshQuery(`deployment/${name}`, () => api('get', '/deployments/{name}', { path: { name } }))
  return <Load query={query}>{(d) => <Editor key={generation} engines={engines} current={d} onReload={reload} />}</Load>
}

/** 打开新建表单时已经填好的内容：来自推荐、模型页或已有的部署。 */
interface Seed {
  form: Partial<DeploymentForm>
  /** 表单没有的字段从这里带过去。 */
  base?: Pick<Deployment, 'spec'>
  service?: string
  preset?: string
  notes?: readonly string[]
  copyOf?: string
  /** 可以顺便加进去的服务。 */
  join?: readonly Service[]
}

function seedFrom(query: URLSearchParams): Seed | undefined {
  const draft = readDraft(query.get('draft'))
  if (draft) return { form: fromDeployment(draft.input), base: { spec: draft.input.spec }, service: draft.service, preset: draft.preset, notes: draft.notes }
  const ref = modelFrom(query)
  return ref && { form: { source: ref.source, modelId: ref.id, revision: ref.revision ?? '', name: defaultName(ref.id) } }
}

/** 复制：打开填好的表单，名字自动不重复。也能从旧修订复制。 */
function Copy({ name, revision, engines }: { name: string; revision?: number; engines: readonly Engine[] }) {
  const { query } = useFreshQuery(`copy/${name}/${revision ?? ''}`, async (): Promise<Seed> => {
    const [d, all, services, revisions] = await Promise.all([
      api('get', '/deployments/{name}', { path: { name } }),
      api('get', '/deployments'),
      api('get', '/services'),
      revision ? api('get', '/deployments/{name}/revisions', { path: { name } }) : [],
    ])
    const spec = revisions.find((r) => r.number === revision)?.spec ?? d.spec
    const next = freeName(name, all.map((x) => x.name))
    return { form: { ...fromDeployment({ ...d, spec }), name: next }, base: { spec }, copyOf: name, join: services.filter((s) => s.spec.targets.some((t) => t.deployment === name)) }
  })
  return <Load query={query}>{(seed) => <Editor engines={engines} seed={seed} />}</Load>
}

const Step = ({ n, title, children }: { n: number; title: string; children: ReactNode }) => (
  <Panel title={<span className="row"><span className="step" aria-hidden>{n}</span>{title}</span>}>{children}</Panel>
)

function Editor({ engines, current, seed: initial, onReload }: { engines: readonly Engine[]; current?: Deployment; seed?: Seed; onReload?: () => void }) {
  // 打开表单时的版本；后台刷新不会改掉正在编辑的内容
  const [base] = useState(current)
  const [seed] = useState(initial)
  const [typed, setForm] = useState<DeploymentForm>(() =>
    current ? fromDeployment(current) : { ...EMPTY_FORM, engine: engines[0]?.name ?? '', engineVersion: engines[0]?.versions[0] ?? '', ...seed?.form })
  const [nameTouched, setNameTouched] = useState(Boolean(seed?.copyOf))
  const [service, setService] = useState(seed?.service)
  const [join, setJoin] = useState<readonly string[]>([])
  const [preset, setPreset] = useState(seed?.preset)
  // 换引擎、填预设之后要告诉用户的事
  const [notes, setNotes] = useState<readonly string[]>([])
  // 配方只用来预填：用户改过启动参数之后就不再动它
  const [argsTouched, setArgsTouched] = useState(Boolean(base ?? seed?.base))
  const identified = useIdentify(typed)
  const recipe = identified.query.data?.recipe
  const advised = recipe?.engines.find((e) => e.engine === typed.engine)
  const fallback = useDefaultProject()
  const form = useMemo(() => {
    const project = typed.project || fallback
    return argsTouched ? { ...typed, project } : { ...typed, project, args: fromLines(advised?.args) }
  }, [typed, fallback, argsTouched, advised])
  const set = (patch: Partial<DeploymentForm>) => setForm((old) => {
    const next = { ...old, ...patch }
    if (!base && !nameTouched && patch.modelId !== undefined) next.name = defaultName(patch.modelId)
    return next
  })
  const bind = (key: { [K in keyof DeploymentForm]: DeploymentForm[K] extends string ? K : never }[keyof DeploymentForm]) => ({
    value: form[key],
    onChange: (e: { target: { value: string } }) => set({ [key]: e.target.value }),
  })
  const setAuto = (autoscale: AutoscaleForm) => set({ autoscale })
  const setArgs = (args: readonly string[]) => {
    setArgsTouched(true)
    set({ args: fromLines(args) })
  }
  const nodes = useNodes().data ?? []
  const deployments = useDeployments().data ?? []
  const presets = usePresets().data ?? []
  const secrets = useSecrets().data ?? []
  const services = useServices().data ?? []
  const versions = useEngineVersions(form.engine || null).data
  const engine = engines.find((e) => e.name === form.engine)
  const perReplica = devicesPerReplica({ layout: formLayout(form) })
  const crossNode = crossNodeHint({ layout: formLayout(form) }, Math.max(0, ...nodes.map((n) => n.devices.length)))
  const deviceModels = [...new Set(nodes.flatMap((n) => n.devices.map((d) => d.model)))]
  const version = versions?.find((v) => v.name === form.engineVersion)?.spec
  const image = version?.image

  const input = useMemo(() => toInput(form, base ?? seed?.base), [form, base, seed])
  const serviceName = service ?? form.name
  const badSelector = badPair(form.selector) ?? badPair(form.env) ?? badPair(form.envSecrets)
  const problem = !form.modelId.trim()
    ? '先填写模型。'
    : !NAME_RULE.test(form.name)
      ? '部署名只能用小写字母、数字、点和短横线，且以字母或数字开头和结尾。'
      : !base && deployments.some((d) => d.name === form.name)
      ? `部署名 ${form.name} 已被占用，请换一个。`
      : !form.engine || !form.engineVersion
        ? '先选择引擎版本。'
        : badSelector
          ? `“${badSelector}”应写成“键=值”。`
          : form.shared && !/^\d+(\.\d+)?\s*([KMGT]i?B?)?$/i.test(form.memoryBudget.trim())
            ? '共享一张卡时要填显存预算，例如 8Gi。'
            : form.adapters.some((a) => !a.name.trim() || !a.model.id.trim())
              ? '每个适配器都要填名字和仓库名。'
              : Math.abs(Number(form.priority) || 0) > 100
                ? '优先级在 -100 到 100 之间。'
                : autoscaleProblem(form.autoscale)

  /** 换引擎时，表单里的参数换成新引擎的写法；换不过去的列出来。 */
  const pickEngine = async (next: Engine) => {
    if (next.name === form.engine) return
    const to = next.versions[0] ?? ''
    const oldArgs = form.args
    // 配方的参数整套都在时，换成新引擎的那一套
    const recipeArgs = advised?.args.every((a) => toLines(oldArgs).includes(a)) ? advised.args : []
    set({ engine: next.name, engineVersion: to })
    setNotes([])
    if (!argsTouched || !version || !oldArgs.trim()) return
    const target = (await api('get', '/engines/{engine}/versions', { path: { engine: next.name } }).catch(() => []))?.find((v) => v.name === to)?.spec
    if (!target) return
    const { args, lost, kept } = switchEngine(version, target, toLines(oldArgs).filter((a) => !recipeArgs.includes(a)))
    const nextArgs = [...args, ...(recipeArgs.length ? (recipe?.engines.find((e) => e.engine === next.name)?.args ?? []) : [])]
    // 等待期间用户又改过，就不覆盖
    setForm((now) => (now.engine === next.name && now.args === oldArgs ? { ...now, args: fromLines(nextArgs) } : now))
    setNotes([
      ...(lost.length ? [`${lost.join('、')}没有带过来：${next.title} 没有对应的参数，或含义不同。`] : []),
      ...(kept.length ? [`${kept.join('、')}不在参数表单里，原样留着。请确认 ${next.title} 认识它。`] : []),
    ])
  }

  const submit = async () => {
    if (base) {
      const ok = await act(
        () => saveDeployment(form.shared, (flags) => api('put', '/deployments/{name}', { path: { name: base.name }, body: { ...input, ...flags } })),
        '已保存，部署会按新修订更新',
        onReload,
      )
      if (ok) go(href('deployments', base.name))
      return
    }
    await createDeployment(input, serviceName.trim(), services, join)
  }

  return (
    <>
      <PageHead
        crumb={base ? { to: href('deployments', base.name), text: base.name } : { to: href('deployments'), text: '部署' }}
        title={base ? `编辑 ${base.name}` : seed?.copyOf ? `复制 ${seed.copyOf}` : '自定义部署'}
        sub={base ? '保存后产生新修订，并滚动更新全部副本。' : '右侧实时显示节点代理将要执行的命令。识别结果只做提示，不会阻止部署。'}
      />
      {base && current && current.version !== base.version && (
        <Callout tone="warn" title="这个部署刚被其他人修改过">
          <p>你正在编辑的是旧版本，保存会失败。重新加载会丢弃你在这里的修改。</p>
          <div className="row mt"><Btn small onClick={onReload}>重新加载</Btn></div>
        </Callout>
      )}
      {seed?.notes && (
        <Callout tone={seed.notes.length ? 'warn' : undefined} title={seed.notes.length ? '已从命令导入，这几处请确认' : '已从命令导入，全部内容都带过来了'}>
          {seed.notes.length > 0 && <ul>{seed.notes.map((text) => <li key={text}>{text}</li>)}</ul>}
        </Callout>
      )}
      <form className="form-page" onSubmit={(e: FormEvent) => e.preventDefault()}>
        <div className="flex min-w-0 flex-col gap-4">
          <Step n={1} title="模型">
            <Segmented label="模型来源" value={form.source} options={form.source === 'imported' ? [...SOURCES, ['imported', '本地导入']] : SOURCES} onChange={(source) => set({ source })} />
            <Field label={form.source === 'local' ? '节点上的绝对路径' : '仓库名'}>
              <Input {...bind('modelId')} placeholder={form.source === 'local' ? '/mnt/models/my-model' : '组织/模型名，例如 Qwen/Qwen3-32B'} />
            </Field>
            {form.source !== 'local' && (
              <div className="grid2">
                <Field label="版本（分支、标签或提交哈希，可选）"><Input {...bind('revision')} placeholder="main" /></Field>
                <Field label="访问令牌（可选）">
                  <Select {...bind('tokenSecret')}>
                    <option value="">用默认配置</option>
                    {secrets.filter((s) => s.type === 'token' || s.name === form.tokenSecret).map((s) => <option key={s.name}>{s.name}</option>)}
                    {form.tokenSecret && !secrets.some((s) => s.name === form.tokenSecret) && <option>{form.tokenSecret}</option>}
                  </Select>
                </Field>
              </div>
            )}
            {!base && form.modelId.trim() && <p className="hint">不想自己填？<a href={deployHref({ source: form.source, id: form.modelId.trim(), revision: form.revision.trim() || undefined })}>按现有机器推荐配置</a></p>}
            <Identify {...identified} onUse={(tp) => set({ tp: String(tp) })} perReplica={form.shared ? undefined : perReplica} />
          </Step>
          <Step n={2} title="引擎">
            <div className="options">
              {engines.map((e) => (
                <button key={e.name} type="button" className="option" aria-pressed={e.name === form.engine} onClick={() => void pickEngine(e)}>
                  <b>{e.title}</b><span>{e.description ?? `${e.versions.length} 个版本`}</span>
                </button>
              ))}
            </div>
            <div className="grid2">
              <Field label="版本">
                <Select {...bind('engineVersion')}>
                  {(engine?.versions ?? []).map((v) => <option key={v}>{v}</option>)}
                  {form.engineVersion && !engine?.versions.includes(form.engineVersion) && <option>{form.engineVersion}</option>}
                </Select>
              </Field>
              <Field label="或直接填镜像（可选）"><Input {...bind('image')} placeholder={image ?? '例如 vllm/vllm-openai:v0.36.0'} /></Field>
            </div>
            <p className="hint">引擎发了新版，直接在这里填新镜像即可，其余启动方式沿用所选版本，平台不需要升级。</p>
          </Step>
          <Step n={3} title="资源">
            <Segmented label="怎样使用加速卡" value={form.shared ? 'shared' : 'whole'} options={[['whole', '占用整张卡'], ['shared', '和其他副本共享一张卡']]} onChange={(v) => set({ shared: v === 'shared' })} />
            {form.shared ? (
              <div className="grid2">
                <Field label="显存预算" hint="这个副本最多用多少显存。没有硬隔离：同卡的副本超出预算时会互相影响。"><Input {...bind('memoryBudget')} placeholder="8Gi" /></Field>
                {version?.memory_budget_args?.length ? (
                  <Field label="额外显存（可选）" hint="包含在预算里，留给引擎参数管不到的部分，如 CUDA 上下文。收到超预算告警时调大它；填 0 表示不预留。"><Input {...bind('memoryOverhead')} placeholder={version.memory_overhead ? `默认 ${version.memory_overhead}` : '默认不预留'} /></Field>
                ) : null}
              </div>
            ) : <>
            <div className="grid3">
              <Field label="张量并行（tp）"><Input type="number" min={1} {...bind('tp')} /></Field>
              <Field label="流水线并行（pp）"><Input type="number" min={1} {...bind('pp')} /></Field>
              <Field label="数据并行（dp）"><Input type="number" min={1} {...bind('dp')} /></Field>
            </div>
            <div className="row">
              <Check checked={form.ep} onChange={(ep) => set({ ep })}>专家并行（MoE 模型）</Check>
              <label className="row tight mt"><span className="small muted">分到几台机器</span><Input className="w-28" type="number" min={1} placeholder="自动" aria-label="分到几台机器" {...bind('nodes')} /></label>
              <span className="space" />
              <span className="mt">每副本 <b data-testid="devices">{perReplica}</b> 张卡</span>
            </div>
            {crossNode && <Note status={WARN}>{crossNode}</Note>}
            </>}
            <div className="row mt">
              <span className="small muted">副本数</span>
              <Segmented label="怎么定副本数" value={form.autoscale.on ? 'auto' : 'fixed'} options={AUTOSCALE_MODES} onChange={(m) => setAuto({ ...form.autoscale, on: m === 'auto' })} />
            </div>
            {form.autoscale.on && <div className="inset"><AutoscaleFields value={form.autoscale} onChange={setAuto} maxInflight={Number(form.maxInflight) || undefined} coldStart={base?.coldStartSeconds} /></div>}
            <div className="grid2">
              {!form.autoscale.on && <Field label="副本数"><Input type="number" min={0} {...bind('replicas')} /></Field>}
              <Field label="加速卡型号">
                <Select {...bind('deviceModel')}>
                  <option value="">不限</option>
                  {deviceModels.map((m) => <option key={m}>{m}</option>)}
                  {form.deviceModel && !deviceModels.includes(form.deviceModel) && <option>{form.deviceModel}</option>}
                </Select>
              </Field>
            </div>
            <Field label="限定节点标签（可选，每行一个）" hint="留空时自动选择节点，优先选已缓存模型的。">
              <Textarea className="min-h-16" {...bind('selector')} placeholder="zone=a" />
            </Field>
          </Step>
          <Step n={4} title="启动参数">
            {version && (
              <>
                <PresetPicker presets={presets} project={form.project} onSaved={setPreset} spec={version} args={toLines(form.args)} current={preset} onPick={(name, args, skipped) => {
                  setPreset(name)
                  setArgs(args)
                  setNotes(skipped.length ? [`${engine?.title ?? form.engine} 没有这些参数，已跳过：${skipped.map(keyTitle).join('、')}。`] : [])
                }} />
                <ParamForm key={`${form.engine}/${form.engineVersion}`} spec={version} args={toLines(form.args)} shared={form.shared} onChange={setArgs} />
              </>
            )}
            {notes.map((text) => <Note key={text} status={WARN}>{text}</Note>)}
            {version?.params?.length ? <h3 className="subhead">原始参数</h3> : null}
            <Textarea aria-label="启动参数" value={form.args} onChange={(e) => { setArgsTouched(true); set({ args: e.target.value }) }} placeholder="--max-model-len=32768" />
            {advised && !argsTouched && <Note>已按模型配方“{recipe?.title}”预填，可以随意修改。{advised.note}</Note>}
            {advised && argsTouched && <Note>模型配方“{recipe?.title}”建议 <code>{advised.args.join(' ')}</code>。{advised.note} <button type="button" className="link" onClick={() => setArgsTouched(false)}>用配方的参数</button></Note>}
            <p className="hint">{version?.params?.length ? '和上面的表单是同一份内容，改哪边都行。' : ''}每行一个，原样传给引擎，平台不校验。和平台生成的参数重复时，以这里为准。</p>
          </Step>
          <Step n={5} title="名字">
            <Field label="部署名" hint={base ? '部署名不能修改。' : undefined}>
              <Input value={form.name} disabled={Boolean(base)} onChange={(e) => { setNameTouched(true); set({ name: e.target.value }) }} />
            </Field>
            <ProjectField value={form.project} onChange={(project) => set({ project })} fixed={Boolean(base)} />
            {!base && (
              <Field label="服务名" hint={<>调用方在 <code>model</code> 字段里填这个名字。留空则不创建服务。</>}>
                <Input value={serviceName} onChange={(e) => setService(e.target.value)} />
              </Field>
            )}
            {seed?.join?.map((s) => (
              <Check key={s.name} checked={join.includes(s.name)} onChange={(on) => setJoin(on ? [...join, s.name] : join.filter((x) => x !== s.name))}>
                也加进服务 {s.name}，权重先为 0：不分流量，之后到“服务”页调整，用来和 {seed.copyOf} 对比
              </Check>
            ))}
          </Step>
          <Advanced form={form} set={set} bind={bind} />
        </div>
        <div className="sticky-side">
          <PreviewPanel input={problem ? null : input} editing={Boolean(base)}>
            {problem && <p className="hint">{problem}</p>}
            <div className="mt"><Btn kind="primary" className="w-full" disabled={Boolean(problem)} onClick={submit}>{base ? '保存并更新' : '创建部署'}</Btn></div>
          </PreviewPanel>
        </div>
      </form>
    </>
  )
}

function Advanced({ form, set, bind }: {
  form: DeploymentForm
  set: (patch: Partial<DeploymentForm>) => void
  bind: (key: 'warmStandby' | 'priority' | 'spreadLabel' | 'groupLabel' | 'maxSessions' | 'maxInflight' | 'pip' | 'apt' | 'pipIndex' | 'env' | 'envSecrets' | 'cpus' | 'memory' | 'shmSize' | 'startupTimeout' | 'drainTimeout' | 'stallTimeout' | 'standbyCaches' | 'include' | 'exclude') => {
    value: string
    onChange: (e: { target: { value: string } }) => void
  }
}) {
  // 已经用到高级选项时默认展开，避免漏看
  const [open] = useState(() => Boolean(form.pip || form.apt || form.env || form.envSecrets || form.trustRemoteCode || form.offline || form.adapters.length || form.spreadLabel || form.groupLabel || form.maxSessions || form.maxInflight || Number(form.warmStandby) || Number(form.priority)))
  return (
    <Panel>
      <details open={open}>
        <summary>高级选项</summary>
        <h3 className="subhead">可用性与排队</h3>
        <div className="grid2">
          <Field label="温备副本数" hint="已加载好但不接请求，也占加速卡。有副本不可用时立即顶上。"><Input type="number" min={0} {...bind('warmStandby')} /></Field>
          <Field label="优先级（-100 到 100）" hint="排队等加速卡时，大的先得到。不会停掉已在运行的副本。"><Input type="number" min={-100} max={100} {...bind('priority')} /></Field>
          <Field label="分散副本的节点标签" hint="例如 rack：同一机架出问题时不会全部失去。默认只按节点分散。"><Input {...bind('spreadLabel')} placeholder="rack" /></Field>
          <Field label="跨节点成员靠近的节点标签" hint="例如 switch：成员尽量放在同一交换机下。"><Input {...bind('groupLabel')} placeholder="switch" /></Field>
          <Field label="每个副本同时处理的请求数" hint="超过的在网关排队，排不下的马上告诉调用方现在忙。压测过才知道填多少，见“容量”页的建议。"><Input type="number" min={0} {...bind('maxInflight')} placeholder="不限" /></Field>
          <Field label="每个副本的实时会话上限"><Input type="number" min={0} {...bind('maxSessions')} placeholder="不限" /></Field>
        </div>
        <Adapters items={form.adapters} source={form.source} onChange={(adapters) => set({ adapters })} />
        <h3 className="subhead">额外依赖</h3>
        <p className="hint">平台在引擎镜像上安装这些包，得到派生镜像。必须写明版本号。</p>
        <div className="grid2">
          <Field label="Python 包（每行一个）"><Textarea {...bind('pip')} placeholder="einops==0.8.1" /></Field>
          <Field label="系统软件（每行一个）"><Textarea {...bind('apt')} placeholder="ffmpeg" /></Field>
        </div>
        <Field label="Python 包的安装源（可选）"><Input {...bind('pipIndex')} placeholder="https://pypi.org/simple" /></Field>
        <h3 className="subhead">环境变量</h3>
        <div className="grid2">
          <Field label="普通变量（每行一个 名字=值）"><Textarea {...bind('env')} placeholder="OMP_NUM_THREADS=8" /></Field>
          <Field label="从凭据取值（每行一个 名字=凭据名）"><Textarea {...bind('envSecrets')} placeholder="HF_TOKEN=hf-token" /></Field>
        </div>
        <h3 className="subhead">容器</h3>
        <div className="grid3">
          <Field label="CPU 核数上限"><Input type="number" min={0} step="0.5" {...bind('cpus')} placeholder="不限" /></Field>
          <Field label="内存上限"><Input {...bind('memory')} placeholder="64Gi" /></Field>
          <Field label="共享内存"><Input {...bind('shmSize')} placeholder="沿用引擎版本" /></Field>
        </div>
        <h3 className="subhead">超时与缓存</h3>
        <div className="grid2">
          <Field label="加载权重超时"><Input {...bind('startupTimeout')} placeholder="按权重大小估算" /></Field>
          <Field label="排空超时"><Input {...bind('drainTimeout')} placeholder="30m" /></Field>
          <Field label="卡死判定时间"><Input {...bind('stallTimeout')} placeholder="60s" /></Field>
          <Field label="热备缓存份数"><Input type="number" min={0} {...bind('standbyCaches')} placeholder="沿用设置，默认 1" /></Field>
          <Field label="只下载这些文件（每行一个通配）"><Textarea {...bind('include')} placeholder="*.safetensors" /></Field>
          <Field label="不下载这些文件（每行一个通配）"><Textarea {...bind('exclude')} placeholder="*.bin" /></Field>
        </div>
        <Check checked={form.offline} onChange={(offline) => set({ offline })}>离线运行：引擎容器不尝试联网取文件</Check>
        <Check checked={form.trustRemoteCode} onChange={(trustRemoteCode) => set({ trustRemoteCode })}>允许运行模型仓库里的代码（trust_remote_code）。只对信任的模型打开。</Check>
      </details>
    </Panel>
  )
}

/** LoRA 适配器：每个都能单独作为服务的分流目标。 */
function Adapters({ items, source, onChange }: { items: readonly Adapter[]; source: DeploymentForm['source']; onChange: (items: Adapter[]) => void }) {
  const set = (at: number, patch: { name?: string; model?: Partial<Adapter['model']> }) =>
    onChange(items.map((a, i) => (i === at ? { name: patch.name ?? a.name, model: { ...a.model, ...patch.model } } : a)))
  return (
    <>
      <div className="row mt"><h3 className="subhead">LoRA 适配器</h3><span className="space" /><Btn small onClick={() => onChange([...items, { name: '', model: { source: source === 'imported' ? 'local' : source, id: '' } }])}>添加适配器</Btn></div>
      <p className="hint">和基础模型一起加载。加好后，在服务的分流里选它。</p>
      {items.map((a, i) => (
        <div className="inset" key={i}>
          <div className="grid2">
            <Field label="适配器名"><Input value={a.name} placeholder="finance" onChange={(e) => set(i, { name: e.target.value })} /></Field>
            <Field label="来源"><Select value={a.model.source} onChange={(e) => set(i, { model: { source: e.target.value as Adapter['model']['source'] } })}>{SOURCES.map(([k, t]) => <option key={k} value={k}>{t}</option>)}{a.model.source === 'imported' && <option value="imported">本地导入</option>}</Select></Field>
            <Field label={a.model.source === 'local' ? '节点上的绝对路径' : '适配器的仓库名'}><Input value={a.model.id} onChange={(e) => set(i, { model: { id: e.target.value } })} /></Field>
            <Field label="版本（可选）"><Input value={a.model.revision ?? ''} placeholder="main" onChange={(e) => set(i, { model: { revision: e.target.value } })} /></Field>
          </div>
          <div className="row end"><Btn small kind="ghost danger" icon={X} onClick={() => onChange(items.filter((_, at) => at !== i))}>移除</Btn></div>
        </div>
      ))}
    </>
  )
}

function useIdentify(form: DeploymentForm): { source: DeploymentForm['source'] | null; query: Query<ModelHints> } {
  const ref = useDebounced(useMemo(
    () => ({ source: form.source, id: form.modelId.trim(), revision: form.revision.trim() || undefined, tokenSecret: form.tokenSecret || undefined }),
    [form.source, form.modelId, form.revision, form.tokenSecret],
  ), 600)
  const query = useQuery(ref.id ? `identify/${JSON.stringify(ref)}` : null, () => api('post', '/models/identify', { body: ref }), 0)
  return { source: ref.id ? ref.source : null, query }
}

function Identify({ source, query: { data, error }, perReplica, onUse }: ReturnType<typeof useIdentify> & { perReplica: number | undefined; onUse: (tp: number) => void }) {
  if (source === null) return null
  if (error) return <div className="inset"><Note>没能识别这个模型：{error.message} 仍可部署，启动后由引擎判断能否运行。</Note></div>
  if (!data) return <div className="inset"><span className="row"><Spinner />正在识别 {sourceLabel(source)} 上的模型…</span></div>
  return <HintsView hints={data} perReplica={perReplica} onUse={onUse} />
}

export function HintsView({ hints, perReplica, onUse }: { hints: ModelHints; perReplica: number | undefined; onUse: (tp: number) => void }) {
  const facts = [
    hints.vision && '能看图',
    hints.architecture && `架构 ${hints.architecture}`,
    hints.sizeBytes && `权重约 ${bytes(hints.sizeBytes)}`,
    hints.contextLength && `上下文 ${hints.contextLength.toLocaleString('zh-CN')} token`,
  ].filter(Boolean)
  const suggested = hints.suggestedDevices
  return (
    <div className="inset">
      {hints.type ? <div><b>识别为</b>&emsp;{[kindLabel(hints.type), ...facts].join(' · ')}</div> : (
        <Note>未能识别模型类型（可能是私有格式）{facts.length > 0 && `，${facts.join(' · ')}`}。仍可部署，启动后由引擎判断能否运行。</Note>
      )}
      {hints.warnings.map((text) => <Note key={text} status={WARN}>{text}</Note>)}
      {suggested !== undefined && perReplica !== undefined && suggested !== perReplica && (
        <Note>建议每副本 {suggested} 张卡。<button type="button" className="link" onClick={() => onUse(suggested)}>填入 tp={suggested}</button></Note>
      )}
    </div>
  )
}

/** 一个副本预计放在哪里；跨节点时逐个列出成员。 */
export function Placement({ title, placement: p }: { title: string; placement: PlacementPreview }) {
  const members = p.members?.length ? p.members : [{ rank: 0, node: p.node, devices: p.devices }]
  return (
    <span>
      {title}{members.length > 1 && ` · ${members.length} 个成员`}
      {members.map((m) => (
        <span key={m.rank} style={members.length > 1 ? { display: 'block' } : undefined}>&emsp;{members.length > 1 && `${m.rank} 号 `}<a href={href('nodes', m.node)}>{m.node}</a> · 卡 {m.devices.join('、')}</span>
      ))}
    </span>
  )
}

const LEVEL_ORDER: Level[] = ['critical', 'serious', 'warn', 'info', 'good']

export function PreviewPanel({ input, editing, children }: { input: DeploymentInput | null; editing: boolean; children: ReactNode }) {
  const settled = useDebounced(input)
  const { data, error } = useQuery(
    settled ? `preview/${JSON.stringify(settled)}` : null,
    () => api('post', '/deployments/preview', { body: settled ?? { name: '', spec: { model: { source: 'local', id: '' }, engine: '', engineVersion: '' } } }),
    0,
  )
  // 新结果回来之前继续显示上一次的，避免边填边闪
  const [shown, setShown] = useState<DeploymentPreview>()
  if (data && data !== shown) setShown(data)
  const stale = input !== settled || (!data && !error)
  const replicas = settled?.autoscale?.max ? settled.autoscale.min : (settled?.replicas ?? 1)
  return (
    <Panel title="预计放置" actions={stale && input ? <Spinner /> : undefined}>
      {!input && !shown && <Empty>填好模型和引擎后，这里显示预计放在哪些节点</Empty>}
      {error && <Note status={WARN}>{error.message}</Note>}
      {shown && !error && (
        <div style={{ opacity: stale ? 0.55 : 1 }} aria-busy={stale}>
          {shown.placements.map((p, i) => (
            <div className="item" key={i}>
              <Placement title={`副本 ${i + 1}`} placement={p} />
              <span className="muted small">{p.reasons?.join('；')}</span>
            </div>
          ))}
          {shown.waiting && <Note status={WARN}>{shown.placements.length < replicas && `${replicas - shown.placements.length} 个副本放不下：`}{shown.waiting}</Note>}
          {editing && shown.rollsOut !== undefined && <Note>{shown.rollsOut ? '保存后会滚动更新全部副本。' : '这次修改不需要重启副本。'}</Note>}
          {shown.hints.toSorted((a, b) => LEVEL_ORDER.indexOf(a.level) - LEVEL_ORDER.indexOf(b.level)).map((h) => (
            <Note key={h.message} status={LEVEL_STATUS[h.level]}>{h.message}</Note>
          ))}
          <h3 className="subhead mb-2.5">等价命令</h3>
          <Code text={shown.command} fixed />
          <p className="hint">这就是节点代理将执行的参数，引擎密钥和凭据已隐藏。可以复制到节点上手动运行来排查问题。</p>
          {shown.dockerfile && <details className="mt small"><summary>派生镜像的构建文件</summary><div className="mt"><Code text={shown.dockerfile} fixed /></div></details>}
        </div>
      )}
      {children}
    </Panel>
  )
}
