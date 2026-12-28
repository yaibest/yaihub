// SPDX-License-Identifier: Apache-2.0
// 部署表单和 DeploymentInput 之间的转换。
import type { Adapter, Deployment, DeploymentInput, DeploymentSpec, ModelSource } from '../api/types.ts'
import { AUTOSCALE_OFF, autoscaleForm, autoscaleInput, NO_AUTOSCALE, type AutoscaleForm } from './autoscale.ts'
import { compact, fromLines, fromPairs, toLines, toPairs } from './text.ts'

export interface DeploymentForm {
  project: string
  name: string
  source: ModelSource
  modelId: string
  revision: string
  tokenSecret: string
  include: string
  exclude: string
  engine: string
  engineVersion: string
  image: string
  tp: string
  pp: string
  dp: string
  ep: boolean
  /** 固定拆到几台机器；空着时一台放不下才拆。 */
  nodes: string
  /** 和其他副本共享一张卡；这时没有并行布局，要填显存预算。 */
  shared: boolean
  memoryBudget: string
  memoryOverhead: string
  replicas: string
  /** 打开以后不看 replicas。 */
  autoscale: AutoscaleForm
  warmStandby: string
  priority: string
  deviceModel: string
  selector: string
  spreadLabel: string
  groupLabel: string
  maxSessions: string
  maxInflight: string
  adapters: Adapter[]
  args: string
  env: string
  envSecrets: string
  pip: string
  apt: string
  pipIndex: string
  cpus: string
  memory: string
  shmSize: string
  startupTimeout: string
  drainTimeout: string
  stallTimeout: string
  standbyCaches: string
  trustRemoteCode: boolean
  offline: boolean
}

export const EMPTY_FORM: DeploymentForm = {
  project: '', name: '', source: 'huggingface', modelId: '', revision: '', tokenSecret: '', include: '', exclude: '',
  engine: '', engineVersion: '', image: '', tp: '1', pp: '1', dp: '1', ep: false, nodes: '', shared: false, memoryBudget: '', memoryOverhead: '',
  replicas: '1', autoscale: NO_AUTOSCALE, warmStandby: '0', priority: '0', deviceModel: '', selector: '', spreadLabel: '', groupLabel: '', maxSessions: '', maxInflight: '', adapters: [],
  args: '', env: '', envSecrets: '', pip: '', apt: '', pipIndex: '', cpus: '', memory: '', shmSize: '',
  startupTimeout: '', drainTimeout: '', stallTimeout: '', standbyCaches: '', trustRemoteCode: false, offline: false,
}

const text = (value: string | number | null | undefined) => (value === undefined || value === null ? '' : String(value))

/** 已有的部署、推荐的配置都能填进表单。 */
export type FormSource = Pick<DeploymentInput, 'name' | 'spec' | 'project' | 'replicas' | 'autoscale' | 'warmStandby' | 'priority' | 'maxInflight'>

export function fromDeployment(d: FormSource): DeploymentForm {
  const { model, resources, placement, extras, ...spec } = d.spec
  return {
    project: text(d.project),
    name: d.name,
    source: model.source,
    modelId: model.id,
    revision: text(model.revision),
    tokenSecret: text(model.tokenSecret),
    include: fromLines(model.include),
    exclude: fromLines(model.exclude),
    engine: spec.engine,
    engineVersion: spec.engineVersion,
    image: text(spec.image),
    tp: text(resources?.layout?.tp ?? resources?.devices ?? 1),
    pp: text(resources?.layout?.pp ?? 1),
    dp: text(resources?.layout?.dp ?? 1),
    ep: resources?.layout?.ep ?? false,
    nodes: text(resources?.layout?.nodes),
    shared: Boolean(resources?.memoryBudget),
    memoryBudget: text(resources?.memoryBudget),
    memoryOverhead: text(resources?.memoryOverhead),
    replicas: text(d.replicas ?? 1),
    autoscale: autoscaleForm(d.autoscale),
    warmStandby: text(d.warmStandby ?? 0),
    priority: text(d.priority ?? 0),
    deviceModel: text(resources?.deviceModel),
    selector: fromPairs(placement?.nodeSelector),
    spreadLabel: text(placement?.spreadLabel),
    groupLabel: text(placement?.groupLabel),
    maxSessions: text(spec.maxSessions),
    maxInflight: d.maxInflight ? text(d.maxInflight) : '',
    adapters: spec.adapters ?? [],
    args: fromLines(spec.args),
    env: fromPairs(spec.env),
    envSecrets: fromPairs(spec.envSecrets),
    pip: fromLines(extras?.pip),
    apt: fromLines(extras?.apt),
    pipIndex: text(extras?.pipIndex),
    cpus: text(resources?.cpus),
    memory: text(resources?.memory),
    shmSize: text(resources?.shmSize),
    startupTimeout: text(spec.startupTimeout),
    drainTimeout: text(spec.drainTimeout),
    stallTimeout: text(spec.stallTimeout),
    standbyCaches: text(spec.standbyCaches),
    trustRemoteCode: spec.trustRemoteCode ?? false,
    offline: spec.offline ?? false,
  }
}

const count = (value: string) => Math.max(1, Math.floor(Number(value) || 1))
const optional = (value: string) => (value.trim() === '' ? undefined : Number(value))

export const formLayout = (f: DeploymentForm) =>
  f.shared
    ? { tp: 1 }
    : {
        tp: count(f.tp),
        ...(count(f.pp) > 1 ? { pp: count(f.pp) } : {}),
        ...(count(f.dp) > 1 ? { dp: count(f.dp) } : {}),
        ...(f.ep ? { ep: true } : {}),
        ...(f.nodes.trim() ? { nodes: count(f.nodes) } : {}),
      }

/** base 是编辑或复制的原配置：表单没有的字段（如部署级环境配置）原样保留。复制时没有 version。 */
export function toInput(f: DeploymentForm, base?: Pick<Deployment, 'spec'> & { version?: number }): DeploymentInput {
  const spec = compact<DeploymentSpec>({
    ...base?.spec,
    model: {
      source: f.source,
      id: f.modelId.trim(),
      revision: f.revision.trim(),
      tokenSecret: f.tokenSecret,
      include: toLines(f.include),
      exclude: toLines(f.exclude),
    },
    engine: f.engine,
    engineVersion: f.engineVersion,
    image: f.image.trim(),
    resources: {
      ...base?.spec.resources,
      devices: undefined, // 统一写成 layout
      layout: formLayout(f),
      memoryBudget: f.shared ? f.memoryBudget.trim() : undefined,
      memoryOverhead: f.shared ? f.memoryOverhead.trim() : undefined,
      deviceModel: f.deviceModel,
      cpus: optional(f.cpus),
      memory: f.memory.trim(),
      shmSize: f.shmSize.trim(),
    },
    placement: { nodeSelector: toPairs(f.selector), spreadLabel: f.spreadLabel.trim(), groupLabel: f.groupLabel.trim() },
    args: toLines(f.args),
    env: toPairs(f.env),
    envSecrets: toPairs(f.envSecrets),
    extras: { pip: toLines(f.pip), apt: toLines(f.apt), pipIndex: f.pipIndex.trim() },
    trustRemoteCode: f.trustRemoteCode || undefined,
    offline: f.offline || undefined,
    startupTimeout: f.startupTimeout.trim(),
    drainTimeout: f.drainTimeout.trim(),
    stallTimeout: f.stallTimeout.trim(),
    standbyCaches: optional(f.standbyCaches),
    maxSessions: optional(f.maxSessions) || undefined,
    adapters: f.adapters.map((a) => compact(a)),
  })
  const count = f.autoscale.on
    ? { autoscale: autoscaleInput(f.autoscale) }
    : { replicas: Math.max(0, Math.floor(Number(f.replicas) || 0)), ...(base?.version ? { autoscale: AUTOSCALE_OFF } : {}) }
  const warmStandby = Math.max(0, Math.floor(Number(f.warmStandby) || 0))
  const priority = Math.trunc(Number(f.priority) || 0)
  const maxInflight = Math.max(0, Math.floor(Number(f.maxInflight) || 0))
  return { ...(f.project ? { project: f.project } : {}), name: f.name.trim(), ...count, warmStandby, priority, maxInflight, spec, ...(base?.version ? { version: base.version } : {}) }
}

/** 由模型名得到默认的部署名。 */
export const defaultName = (modelId: string): string =>
  (modelId.split('/').filter(Boolean).pop() ?? '').toLowerCase().replace(/[^a-z0-9.-]+/g, '-').replace(/^[-.]+|[-.]+$/g, '').slice(0, 63)

/** 名字被占用时加后缀，直到不重复。 */
export function freeName(want: string, taken: readonly string[]): string {
  let name = want
  for (let i = 2; taken.includes(name); i++) name = `${want.slice(0, 63 - `-${i}`.length)}-${i}`
  return name
}

export const NAME_RULE = /^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$/
