// SPDX-License-Identifier: Apache-2.0
// 假控制面：按 OpenAPI 的形状回答，开发服务器和测试共用。只用于开发，不进产物。
import { parse } from 'yaml'
import type { Attention, Benchmark, BenchmarkInput, CheckResult, Deployment, DeploymentCapacity, DeploymentInput, DeploymentPreview, Device, EnvSettings, FieldChangeList, LogLine, MetricSeries, Node, Pool, Project, Role, Service, UsageGroup, UsageRow, Voice } from './types.ts'
import type { MyQuota, Preset, Quota, QuotaUsed, RecommendInput, Schemas, Tuning, TuningInput } from '../src/api/types.ts'
import { busy } from '../src/lib/format.ts'
import { devicesPerReplica, memberCount } from '../src/lib/layout.ts'
import { createState, resetOf, type MockState } from './data.ts'
import { PRESETS, recommend, searchHub } from './deploy.ts'

const PREFIX = '/api/v1'
const RANK: Record<Role, number> = { user: 0, viewer: 1, operator: 2, admin: 3 }

class Fail extends Error {
  constructor(readonly status: number, readonly code: string, message: string) {
    super(message)
  }
}
const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json', ...headers } })
const none = () => new Response(null, { status: 204 })
const find = <T>(items: readonly T[], test: (item: T) => boolean, what: string): T => {
  const item = items.find(test)
  if (!item) throw new Fail(404, 'not_found', `找不到${what}。它可能已经被删除，请刷新列表。`)
  return item
}
/** 有额度才有已用量；改了额度，用掉的不变。 */
const usedOf = (quota: Quota | null | undefined, old?: QuotaUsed | null, tokens = 0): QuotaUsed | undefined => (quota?.period ? { ...(old ?? { tokens, requests: Math.round(tokens / 4000), images: 0 }), resetsAt: resetOf(quota.period) } : undefined)
const sameVersion = (current: number, sent: number | undefined) => {
  if (sent !== current) throw new Fail(409, 'stale', '其他人刚修改过它。请重新加载后再改，避免覆盖对方的修改。')
}
const wave = (base: number, spread: number, minutes: number, seed = 0): number[][] => {
  const end = Math.floor(Date.now() / 60_000) * 60
  return Array.from({ length: 60 }, (_, i) => [end - (59 - i) * minutes, Math.max(0, Math.round((base + Math.sin(i / 6 + seed) * spread + Math.sin(i * 1.7 + seed) * spread * 0.3) * 10) / 10)])
}
const csv = (rows: readonly object[]) => {
  const keys = Object.keys(rows[0] ?? {})
  const text = [keys.join(','), ...rows.map((r) => keys.map((k) => JSON.stringify((r as Record<string, unknown>)[k] ?? '')).join(','))].join('\n')
  return new Response('\uFEFF' + text, { headers: { 'Content-Type': 'text/csv; charset=utf-8' } })
}
const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))

/** 一张简单的渐变图，代替引擎画的图。 */
const picture = (i: number) => `<svg xmlns="http://www.w3.org/2000/svg" width="512" height="512"><defs><linearGradient id="g"><stop stop-color="hsl(${200 + i * 50} 70% 60%)"/><stop offset="1" stop-color="hsl(${260 + i * 50} 70% 35%)"/></linearGradient></defs><rect width="512" height="512" fill="url(#g)"/><circle cx="${170 + i * 50}" cy="200" r="70" fill="white" opacity=".8"/></svg>`

function wavTone(): Uint8Array<ArrayBuffer> {
  const rate = 16000
  const samples = rate * 2
  const view = new DataView(new ArrayBuffer(44 + samples * 2))
  const text = (at: number, s: string) => [...s].forEach((c, i) => view.setUint8(at + i, c.charCodeAt(0)))
  text(0, 'RIFF'); view.setUint32(4, 36 + samples * 2, true); text(8, 'WAVEfmt '); view.setUint32(16, 16, true); view.setUint16(20, 1, true); view.setUint16(22, 1, true)
  view.setUint32(24, rate, true); view.setUint32(28, rate * 2, true); view.setUint16(32, 2, true); view.setUint16(34, 16, true); text(36, 'data'); view.setUint32(40, samples * 2, true)
  for (let i = 0; i < samples; i++) view.setInt16(44 + i * 2, Math.sin((i / rate) * 440 * 2 * Math.PI) * 6000 * Math.exp((-3 * i) / samples), true)
  return new Uint8Array(view.buffer)
}

export interface Mock {
  state: MockState
  handle: (req: Request) => Promise<Response>
  authorized: (token: string) => boolean
  logs: (deployment: string, replica: string | null) => LogLine[]
}

export function createMock(options: { delay?: number } = {}): Mock {
  const state = createState()
  const tokens = new Map(state.users.map((u) => [`mock-${u.name}`, u.name]))
  const watchers = new Set<ReadableStreamDefaultController<Uint8Array>>()
  let nextId = 600
  const encoder = new TextEncoder()

  const emit = (object: string, message: string, actor?: string, level: 'info' | 'good' | 'warn' = 'info') => {
    const event = { id: ++nextId, time: new Date().toISOString(), level, object, reason: 'Changed', message, actor }
    state.events.unshift(event)
    for (const watcher of watchers) {
      try {
        watcher.enqueue(encoder.encode(`id: ${event.id}\ndata: ${JSON.stringify(event)}\n\n`))
      } catch {
        watchers.delete(watcher)
      }
    }
  }
  const projectView = (p: MockState['projects'][number]): Project => {
    const own = <T extends { project?: string }>(items: readonly T[]) => items.filter((x) => x.project === p.name)
    const person = (name: string) => state.people[`${p.name}/${name}`]
    const mine = new Set(own(state.deployments).map((d) => d.name))
    return {
      ...p, devicesUsed: state.nodes.flatMap((n) => n.devices).filter((d) => mine.has(d.deployment ?? '')).length, deployments: mine.size, services: own(state.services).length, apiKeys: own(state.keys).filter((k) => !k.revoked).length, secrets: own(state.secrets).length,
      members: state.users.filter((u) => u.projects?.includes(p.name)).map((u) => ({ user: u.name, role: u.role, fromGroup: u.source === 'ldap', admin: u.adminProjects?.includes(p.name) ?? false, disabled: u.suspended?.includes(p.name) ?? false, quota: person(u.name)?.quota, quotaUsed: usedOf(person(u.name)?.quota ?? p.personQuota, undefined, person(u.name)?.used) })),
    }
  }
  const poolView = (p: MockState['pools'][number]): Pool => {
    const nodes = state.nodes.filter((n) => n.pool === p.name)
    const devices = nodes.flatMap((n) => n.devices)
    return { ...p, nodes: nodes.map((n) => n.name), devices: devices.length, devicesUsed: devices.filter(busy).length, projects: state.projects.filter((x) => x.pools?.includes(p.name)).map((x) => x.name) }
  }
  const free = (n: Node) => (n.state === 'online' && !n.cordoned ? n.devices.filter((d) => !d.deployment && d.health === 'healthy') : [])

  function preview(input: DeploymentInput): DeploymentPreview {
    const need = devicesPerReplica(input.spec.resources)
    const selector = Object.entries(input.spec.placement?.nodeSelector ?? {})
    const pools = state.nodes.filter((n) => selector.every(([k, v]) => n.labels?.[k] === v)).map((n) => ({ n, cards: free(n) }))
    const placements: DeploymentPreview['placements'] = []
    for (let i = 0; i < (input.replicas ?? 1); i++) {
      const members = memberCount(input.spec.resources, Math.max(0, ...pools.map((p) => p.n.devices.length)))
      const roomy = members > 1 ? pools.filter((p) => p.cards.length >= need / members).slice(0, members) : []
      if (members > 1 && roomy.length === members) {
        const placed = roomy.map((p, rank) => ({ rank, node: p.n.name, devices: p.cards.splice(0, need / members).map((d) => d.index) }))
        placements.push({ node: placed[0]?.node ?? '', devices: placed[0]?.devices ?? [], members: placed, reasons: ['成员之间走 RDMA'] })
        continue
      }
      const pool = pools.filter((p) => p.cards.length >= need).sort((a, b) => b.cards.length - a.cards.length)[0]
      if (!pool) break
      const cached = state.models.some((m) => m.name === input.spec.model.id && m.caches.some((c) => c.node === pool.n.name && c.state === 'complete'))
      placements.push({ node: pool.n.name, devices: pool.cards.splice(0, need).map((d) => d.index), reasons: [cached ? '已缓存模型' : '需要下载模型'] })
    }
    const version = state.versions.find((v) => v.engine === input.spec.engine && v.name === input.spec.engineVersion)
    const l = input.spec.resources?.layout
    const old = state.deployments.find((d) => d.name === input.name)
    return {
      devicesPerReplica: need, placements, rollsOut: old && JSON.stringify(old.spec) !== JSON.stringify(input.spec),
      waiting: placements.length < (input.replicas ?? 1) ? `没有节点同时空闲 ${need} 张卡` : undefined,
      command: ['docker run -d', `--name yaihub-${input.name}-r1`, `--gpus '"device=${placements[0]?.devices.join(',') ?? '?'}"'`, '--network host --shm-size 16g', `-v /var/lib/yaihub/models/${input.spec.model.source}/${input.spec.model.id}:/model:ro`,
        ...Object.entries(input.spec.env ?? {}).map(([k, v]) => `-e ${k}=${v}`), ...Object.keys(input.spec.envSecrets ?? {}).map((k) => `-e ${k}=<已隐藏>`),
        input.spec.image ?? version?.spec.image ?? '?', '--model=/model', `--served-model-name=${input.name}`, '--port=20031', '--api-key=<已隐藏>', `--tensor-parallel-size=${l?.tp ?? 1}`, ...(input.spec.args ?? [])].join(' \\\n  '),
      dockerfile: input.spec.extras?.pip ? `FROM ${input.spec.image ?? version?.spec.image}\nRUN pip install --no-cache-dir ${input.spec.extras.pip.join(' ')}\n` : undefined,
      hints: need === 1 && /32B|35B|70B/i.test(input.spec.model.id) ? [{ level: 'warn', message: '单张 80 GB 卡放下权重后，留给 KV 缓存的空间不多，长上下文可能显存不足。' }] : [],
    }
  }

  const diff = (a: object, b: object, prefix = ''): FieldChangeList => {
    const x = a as Record<string, unknown>
    const y = b as Record<string, unknown>
    return [...new Set([...Object.keys(x), ...Object.keys(y)])].flatMap((k) => {
      const [m, n] = [x[k], y[k]]
      if (JSON.stringify(m) === JSON.stringify(n)) return []
      if (m && n && typeof m === 'object' && typeof n === 'object' && !Array.isArray(m)) return diff(m, n, `${prefix}${k}.`)
      const show = (v: unknown) => (v === undefined ? undefined : typeof v === 'string' ? v : JSON.stringify(v))
      return [{ field: prefix + k, from: show(m), to: show(n) }]
    })
  }

  const revise = (d: Deployment, spec: Deployment['spec'], actor: string, allowDowntime?: boolean) => {
    if (d.replicas === 1 && d.ready === 1 && !allowDowntime) throw new Fail(409, 'confirm_required', `部署 ${d.name} 只有 1 个副本，且没有空闲资源先起新副本。继续更新会中断服务约 3 分钟。`)
    const from = d.revision
    d.spec = spec
    d.revision++
    ;(state.revisions[d.name] ??= []).push({ number: d.revision, spec, image: `${spec.engine}@sha256:0000`, createdAt: new Date().toISOString(), createdBy: actor })
    if (d.replicas > 0) Object.assign(d, { state: 'updating', rollout: { from, to: d.revision, updated: 0, total: d.replicas } })
    for (const r of state.replicas.filter((x) => x.deployment === d.name && x.state === 'failed')) {
      Object.assign(r, { state: 'starting', diagnosis: undefined, revision: d.revision })
      const m = r.members[0]
      if (m) Object.assign(m, { phase: 'prepare_image', progress: 0.1, attempt: 1 })
    }
    emit(`deployment/${d.name}`, `开始滚动更新：修订 ${from} → ${d.revision}`, actor)
  }

  const attention = (): Attention[] => [
    ...state.nodes.filter((n) => n.state === 'lost').map((n): Attention => ({ level: 'serious', object: `node/${n.name}`, title: '失联', message: `最后心跳 ${Math.round((Date.now() - Date.parse(n.lastSeen ?? '')) / 1000)} 秒前。网关已停止向它转发请求，副本将自动迁移。`, since: n.lastSeen })),
    ...state.replicas.filter((r) => r.state === 'failed').map((r): Attention => ({ level: 'critical', object: `deployment/${r.deployment}`, title: '失败', message: `副本 #${r.index} 启动失败：${r.diagnosis?.title}。${r.diagnosis?.advice ?? ''}`, since: r.diagnosis?.at })),
    ...state.deployments.filter((d) => d.state === 'waiting').map((d): Attention => ({ level: 'warn', object: `deployment/${d.name}`, title: '等待资源', message: d.message ?? '' , since: d.updatedAt })),
    ...state.deployments.filter((d) => d.nearLimit).map((d): Attention => ({ level: 'warn', object: `deployment/${d.name}`, title: '接近上限', message: d.nearLimitReason ?? '' })),
    ...state.services.flatMap((s): Attention[] => (s.usingFallback ? [{ level: s.usingFallback.busy ? 'warn' : 'serious', object: `service/${s.name}`, title: '正在用备用目标', message: `分流的部署都用不了，请求转给了 ${s.usingFallback.target}`, since: s.usingFallback.since }] : [])),
    ...state.services.flatMap((s): Attention[] => (s.overloadedSince ? [{ level: 'warn', object: `service/${s.name}`, title: '忙不过来，在拒绝请求', message: '副本都在处理上限那么多的请求，排队的也满了，或等得太久。可以增加副本；常常这样时，也可以给它设备用目标', since: s.overloadedSince }] : [])),
  ]

  const metrics = (minutes: number, kind: 'deployment' | 'node', names: string[]): MetricSeries[] => {
    const step = (minutes * 60) / 60
    if (kind === 'node') return [
      ...names.map((name, i): MetricSeries => ({ name: 'device_utilization', unit: '%', labels: { device: name }, points: wave(60 + i * 3, 15, step, i) })),
      { name: 'memory_bytes', unit: 'bytes', points: wave(310, 12, step).map(([t = 0, v = 0]) => [t, v * 2 ** 30]) },
      { name: 'disk_used_percent', unit: '%', points: wave(54, 1, step) },
    ]
    return [
      { name: 'requests', unit: '次/秒', points: wave(14, 5, step) },
      { name: 'ttft', unit: 'ms', labels: { quantile: 'P50' }, points: wave(170, 20, step) }, { name: 'ttft', unit: 'ms', labels: { quantile: 'P95' }, points: wave(310, 60, step, 1) },
      ...names.map((name, i): MetricSeries => ({ name: 'kv_usage', unit: '%', labels: { replica: name }, points: wave(55 + i * 18, 9, step, i) })),
      { name: 'waiting', unit: '个', points: wave(2, 2, step) },
    ]
  }

  /** 一个小时或一天里，每把密钥、每个服务一行；最终用户只有打开了统计的密钥才有。 */
  function usageOf(query: URLSearchParams, mine: (row: { key?: string; project?: string }) => boolean, size: number, people: boolean): UsageRow[] {
    const since = Date.parse(query.get('since') ?? '') || Date.now() - 86400_000
    const pairs = [['k1', '客服系统', 'qwen4', 700], ['k1', '客服系统', 'asr', 160], ['k2', '知识库', 'embed', 420], ['k2', '知识库', 'chat-default', 1200], ['k5', '林的笔记本', 'qwen4', 31], ['k1', '客服系统', 'image', 12], ['playground/lin', '控制台体验', 'qwen4', 9], ['playground/zhang', '控制台体验', 'asr', 4], ['k2', '知识库', 'qwen4-max', 5]] as const
    const is = (name: string, value: string | undefined) => (query.get(name) || value) === value
    const rows: UsageRow[] = []
    for (let t = (people ? Math.floor : Math.ceil)(since / size) * size; t < Date.now(); t += size) {
      for (const [key, keyName, service, base] of pairs) {
        const project = service === 'asr' ? 'speech' : 'default'
        const own = state.keys.find((k) => k.id === key)
        const user = key.startsWith('playground/') ? key.slice('playground/'.length) : own?.person
        if (!is('key', key) || !is('service', service) || !is('project', project) || !is('user', user) || !mine({ key, project })) continue
        const spec = state.services.find((s) => s.name === service)?.spec
        const [target, price] = [spec?.targets[0]?.external ? `external/${spec.targets[0].external}` : spec?.targets[0]?.deployment, spec?.price]
        const all = Math.round((base * (size / 3600_000)) * (0.6 + 0.4 * Math.sin((t / 86400_000) * 2 * Math.PI - 1)))
        const add = (requests: number, more: Partial<UsageRow> = {}) => {
          const [inputTokens, outputTokens] = service === 'image' ? [0, 0] : [requests * 1840, service === 'embed' ? 0 : requests * 310]
          const cachedTokens = outputTokens && Math.round(inputTokens * 0.62)
          const images = service === 'image' ? requests * 2 : 0
          const cost = price ? ((inputTokens - cachedTokens) * (price.input ?? 0) + cachedTokens * (price.cachedInput ?? price.input ?? 0) + outputTokens * (price.output ?? 0)) / 1e6 + images * (price.image ?? 0) : 0
          rows.push({ project, time: new Date(t).toISOString(), key, keyName, user, service, target, requests, inputTokens, outputTokens, cachedTokens, reasoningTokens: service === 'qwen4' ? Math.round(outputTokens * 0.4) : 0, images, cost, errors: Math.round(requests * 0.002), rejected: service === 'chat-default' ? Math.round(requests * 0.004) : 0, ttftP50: 170, ttftP95: 312, latencyP50: 2100, latencyP95: 6400, ...more })
        }
        if (!people) add(all)
        else if (own?.endUsers && own.endUsers !== 'off') {
          for (let i = 0; i < 130; i++) if (is('endUser', `工号 ${10231 + i}`)) add(Math.ceil((all * 0.02) / (1 + i / 12)), { endUser: `工号 ${10231 + i}` })
          if (!query.get('endUser')) add(Math.ceil(all * 0.05))
        }
      }
    }
    return rows
  }
  /** 按 groupBy 和 step 合并。 */
  function usage(query: URLSearchParams, mine: (row: { key?: string; project?: string }) => boolean): UsageRow[] {
    const by = (query.get('groupBy') || 'key,service,project').split(',') as UsageGroup[]
    const people = by.includes('endUser') || Boolean(query.get('endUser'))
    const total = query.get('step') === 'total'
    const raw = usageOf(query, mine, people || query.get('step') === 'day' ? 86400_000 : 3600_000, people)
    const out = new Map<string, UsageRow>()
    for (const row of raw) {
      const { time, key, keyName, user, service, project, target, endUser, ...numbers } = row
      const names = Object.fromEntries(by.map((g) => [g, { key, user, service, project, target, endUser }[g]]))
      const id = JSON.stringify([total || time, names])
      const old = out.get(id)
      if (!old) out.set(id, { time: total ? (raw[0]?.time ?? time) : time, ...names, ...(by.includes('key') && { keyName, user }), ...numbers })
      else for (const c of ['requests', 'inputTokens', 'outputTokens', 'cachedTokens', 'reasoningTokens', 'images', 'cost', 'errors', 'rejected'] as const) old[c] = (old[c] ?? 0) + (row[c] ?? 0)
    }
    const rows = [...out.values()]
    return total ? rows.sort((a, b) => b.inputTokens + b.outputTokens - a.inputTokens - a.outputTokens || b.requests - a.requests) : rows
  }

  const capacity = (d: Deployment, target?: number): DeploymentCapacity => {
    const b = d.headroom === undefined ? undefined : state.benchmarks.find((x) => x.deployment === d.name && x.capacity)
    const unit = d.kind === 'asr' || d.kind === 'tts' ? 'requests' : 'tokens'
    const load = 51_000
    const series: MetricSeries[] = [{ name: 'load', points: wave(load, 6000, 1440) }]
    if (!b?.capacity) return { unit, load, profiles: [], readyReplicas: d.ready, series, message: '这组配置还没有压测过，算不出余量。' }
    const perReplica = b.capacity.tokenRate
    const profile = { id: b.profileId ?? '', benchmarkId: b.id, model: d.spec.model.id, engine: `${d.spec.engine} ${d.spec.engineVersion}`, args: d.spec.args, device: 'H100 80GB × 2', type: 'chat', shape: b.shape, slo: b.slo, capacity: b.capacity, expired: false, createdAt: b.createdAt }
    const goal = target ?? 55_000
    const replicas = Math.ceil(goal / (perReplica * 0.8))
    return {
      unit, load, peakLoad: 55_000, perReplica, capacity: perReplica * d.ready, readyReplicas: d.ready, headroom: d.headroom, daysToLimit: 11, profile,
      maxInflight: b.capacity.lowerBound ? { value: 0, benchmarkId: b.id, measuredAt: b.createdAt, message: `那次压测没有压到上限，只知道不低于 ${b.capacity.concurrency}。请把最大并发调大，再压一次` } : { value: Math.floor(b.capacity.concurrency ?? 0), benchmarkId: b.id, measuredAt: b.createdAt },
      profiles: [profile, { ...profile, id: 'p-old', benchmarkId: 'b1', expired: true, expiredReason: '启动参数变了' }],
      series: [...series, { name: 'capacity', points: wave(perReplica * d.ready, 0, 1440) }],
      advice: { target: goal, replicas, current: d.replicas, message: `达到 ${goal} token/秒需要 ${replicas} 个副本，现在有 ${d.replicas} 个。`, placements: replicas > d.replicas ? [{ node: 'gpu-03', devices: [1, 2] }] : [] },
    }
  }

  async function playground(path: string, req: Request): Promise<Response> {
    const isForm = req.headers.get('Content-Type')?.startsWith('multipart/')
    const input = (isForm ? Object.fromEntries((await req.formData()).entries()) : await req.clone().json()) as { model: string; n?: number | string; size?: string }
    const { model } = input
    const s = find(state.services, (x) => x.name === model, `服务 ${model}`)
    const target = s.spec.targets[0]?.deployment ?? ''
    const replica = state.replicas.find((r) => r.deployment === target && r.state === 'running')
    const external = s.spec.targets[0]?.external
    if (!replica && !external) throw new Fail(503, 'unavailable', `服务 ${model} 没有可用的副本。请在“部署”页查看 ${target} 的状态。`)
    const headers = { 'X-Yaihub-Replica': external ? `external/${external}` : `${target}/${replica?.index}` }
    if (path === 'v1/audio/transcriptions') return json({ text: '各位同事下午好，今天我们主要讨论下季度的推理集群扩容计划。' }, 200, headers)
    if (path === 'v1/audio/speech') return new Response(wavTone(), { headers: { 'Content-Type': 'audio/wav', ...headers } })
    if (path === 'v1/images/generations' || path === 'v1/images/edits') {
      await sleep(options.delay ? 1500 : 0)
      return json({ created: 0, data: Array.from({ length: Number(input.n ?? 1) }, (_, i) => ({ b64_json: btoa(picture(i)), url: null })), output_format: 'svg+xml', size: input.size ?? '1024x1024' }, 200, headers)
    }
    if (path !== 'v1/chat/completions') throw new Fail(404, 'not_found', '这个接口没有开放。')
    const answer = '长城是中国古代修建的大型军事防御工程，东起山海关，西至嘉峪关。\n它最早的部分始建于春秋战国时期，明代进行了大规模修筑。\n如今它是世界文化遗产。'
    const stream = new ReadableStream<Uint8Array>({
      async start(controller) {
        const write = (data: unknown) => controller.enqueue(encoder.encode(`data: ${typeof data === 'string' ? data : JSON.stringify(data)}\n\n`))
        try {
          await sleep(options.delay ? 250 : 0)
          for (let i = 0; i < answer.length; i += 4) {
            write({ choices: [{ index: 0, delta: { content: answer.slice(i, i + 4) } }] })
            await sleep(options.delay ? 25 : 0)
          }
          write({ choices: [], usage: { prompt_tokens: 9, completion_tokens: 46 } })
          write('[DONE]')
          controller.close()
        } catch {
          // 客户端中途断开
        }
      },
    })
    return new Response(stream, { headers: { 'Content-Type': 'text/event-stream', ...headers } })
  }

  async function route(req: Request): Promise<Response> {
    const url = new URL(req.url)
    const path = url.pathname.slice(PREFIX.length)
    const parts = path.split('/').filter(Boolean).map(decodeURIComponent)
    const [root = '', name = '', sub = '', id = '', leaf = ''] = parts
    const { method } = req
    const q = url.searchParams
    // 请求体的形状由前端按 OpenAPI 生成的类型保证
    const body = async <T>() => (await req.json()) as T

    if (path === '/auth/methods') return json({ oidc: state.settings.identity?.oidc?.enabled ? state.settings.identity.oidc.title : undefined, ldap: state.settings.identity?.ldap?.enabled ?? false })
    if (path === '/auth/oidc/login') return new Response(null, { status: 302, headers: { Location: '/#/login?code=mock-code' } })
    if (path === '/auth/oidc/exchange') {
      if ((await body<{ code: string }>()).code !== 'mock-code') throw new Fail(401, 'unauthorized', '登录代码无效或已过期，请重新登录。')
      return json({ token: 'mock-zhang', mustChangePassword: false })
    }
    if (path === '/login') {
      const { username, password } = await body<{ username: string; password: string }>()
      const u = state.users.find((x) => x.name === username && x.password === password)
      if (!u) throw new Fail(401, 'unauthorized', '用户名或密码不对。')
      if (u.disabled) throw new Fail(403, 'forbidden', '这个账号已停用，请联系管理员。')
      u.lastLoginAt = new Date().toISOString()
      return json({ token: `mock-${u.name}`, mustChangePassword: u.mustChangePassword ?? false })
    }
    const token = req.headers.get('Authorization')?.replace(/^Bearer /, '') ?? ''
    const user = state.users.find((u) => u.name === tokens.get(token))
    if (!user) throw new Fail(401, 'unauthorized', '登录已过期，请重新登录。')
    const need = (role: Role) => {
      if (RANK[user.role] < RANK[role]) throw new Fail(403, 'forbidden', '你的角色不能执行这个操作，请联系管理员。')
    }
    const { password: _, ...me } = user
    if (path === '/me') return json(me)
    if (path === '/logout') return none()
    if (path === '/me/password') {
      const p = await body<{ oldPassword: string; newPassword: string }>()
      if (p.oldPassword !== user.password) throw new Fail(400, 'invalid', '当前密码不对。')
      user.password = p.newPassword
      user.mustChangePassword = false
      return none()
    }
    if (path === '/me/usage') {
      const mine = state.projects.filter((p) => user.projects?.includes(p.name)).flatMap((p): MyQuota[] => {
        const who = state.people[`${p.name}/${user.name}`]
        const quota = who?.quota ?? p.personQuota
        const [person, project] = [usedOf(quota, undefined, who?.used), p.quotaUsed]
        return [...(quota && person ? [{ layer: 'person' as const, project: p.name, quota, used: person }] : []), ...(p.quota && project ? [{ layer: 'project' as const, project: p.name, quota: p.quota, used: project }] : [])]
      })
      const keys = state.keys.flatMap((k): MyQuota[] => (k.person === user.name && !k.revoked && k.quota && k.quotaUsed ? [{ layer: 'key', project: k.project ?? '', key: k.id, keyName: k.name, quota: k.quota, used: k.quotaUsed }] : []))
      return json([...mine, ...keys])
    }
    if (parts[0] === 'me' && parts[1] === 'api-keys') {
      const own = () => state.keys.filter((k) => k.person === user.name && !k.revoked)
      if (method === 'GET') return json(own())
      const until = (days = 90) => new Date(Date.now() + days * 86400_000).toISOString()
      if (parts[2]) {
        const k = find(own(), (x) => x.id === parts[2], '这个密钥')
        if (method === 'DELETE') {
          k.revoked = true
          return none()
        }
        if (parts[3] === 'quota') {
          const quota = await body<Quota>()
          return json(Object.assign(k, { quota, quotaUsed: usedOf(quota, k.quotaUsed), version: k.version + 1 }))
        }
        return json(Object.assign(k, { expiresAt: until((await body<{ days?: number }>()).days), version: k.version + 1 }))
      }
      const input = await body<{ name: string; project?: string; services?: string[]; days?: number; quota?: Quota }>()
      const p = find(state.projects, (x) => x.name === (input.project ?? user.projects?.[0]), `项目 ${input.project}`)
      if (!p.selfService) throw new Fail(403, 'forbidden', `项目 ${p.name} 没有打开密钥自助。请找项目管理员要一把密钥`)
      const k = { id: `k${++nextId}`, name: input.name, project: p.name, services: input.services ?? [], person: user.name, owner: user.name, prefix: 'yk_5d1c', version: 1, createdAt: new Date().toISOString(), requestsToday: 0, quota: input.quota, quotaUsed: usedOf(input.quota), expiresAt: until(input.days) }
      state.keys.unshift(k)
      return json({ key: 'yk_5d1c9b0e4f7a2c8d6e3b1f0a9c8d7e6f', apiKey: k }, 201)
    }
    if (path === '/auth/ldap/check') {
      need('admin')
      if (method === 'POST') {
        const { confirm = [] } = await body<{ confirm?: string[] }>()
        const held = state.directory.held.filter((h) => !confirm.includes(h.user))
        state.directory = { checkedAt: new Date().toISOString(), checked: 128, changed: state.directory.held.length - held.length, held }
      }
      return json(state.directory)
    }
    // 使用者只看得到自己项目的服务、自己的用量；当了项目管理员的，再加上那个项目的密钥和用量
    const plain = user.role === 'user'
    const sees = (project = '') => user.role === 'admin' || Boolean(user.projects?.includes(project) && !user.suspended?.includes(project))
    const manages = (project = '') => user.role === 'admin' || Boolean(user.adminProjects?.includes(project))
    const mine = (row: { key?: string; project?: string }) => row.key === `playground/${user.name}` || state.keys.some((k) => k.id === row.key && k.person === user.name) || (plain ? manages(row.project) : sees(row.project))
    if (plain && !['playground', 'services', 'voices', 'settings', 'projects', 'api-keys', 'usage', 'requests'].includes(root)) need('viewer')
    if (root === 'playground') return playground(parts.slice(1).join('/'), req)
    const reading = method === 'GET' || path === '/deployments/preview' || path === '/deployments/recommend' || path === '/models/identify'
    const adminOnly = ['users', 'service-accounts'].includes(root) || (!reading && ['secrets', 'settings', 'gateways', 'projects', 'pools', 'node-upgrades', 'external-providers'].includes(root)) || (root === 'nodes' && !sub && ['PUT', 'DELETE'].includes(method))
    const connectivity = root === 'nodes' && sub === 'actions'
    const inProject = root === 'api-keys' || (root === 'projects' && ['members', 'self-service', 'person-quota'].includes(sub ?? '')) // 项目管理员也能改，下面再核对是哪个项目
    if (inProject) {
      if (!reading && !user.adminProjects?.length) need('admin')
    } else if (adminOnly) need('admin')
    else if (!reading && !connectivity) need('operator')

    switch (root) {
      case 'overview': {
        const all = state.nodes.flatMap((n) => n.devices)
        const count = (s: Node['state']) => state.nodes.filter((n) => n.state === s).length
        return json({
          nodes: { online: count('online'), lost: count('lost'), maintenance: count('maintenance') }, devices: all.length, devicesUsed: all.filter(busy).length,
          replicasReady: state.deployments.reduce((n, d) => n + d.ready, 0), replicasWanted: state.deployments.reduce((n, d) => n + d.replicas, 0), attention: attention(), events: state.events.slice(0, 20),
          requests: { name: 'requests', unit: '次/秒', points: wave(43, 9, 60) }, ttft: { name: 'ttft', unit: 'ms', points: wave(305, 40, 60, 2) }, errors: { name: 'errors', unit: '次/分钟', points: wave(0.8, 0.7, 60, 1) },
        })
      }
      case 'users': {
        const visible = (u: MockState['users'][number]) => ({ ...u, password: undefined })
        if (method === 'GET') return json(state.users.map(visible))
        if (method === 'DELETE') {
          state.users = state.users.filter((u) => u.name !== name)
          return none()
        }
        const input = await body<{ name: string; role: Role; password?: string; disabled?: boolean; projects?: string[] }>()
        if (method === 'POST') {
          if (state.users.some((u) => u.name === input.name)) throw new Fail(409, 'conflict', `用户 ${input.name} 已存在，请换一个名字。`)
          const u = { ...input, password: input.password ?? '', mustChangePassword: true, createdAt: new Date().toISOString() }
          state.users.push(u)
          tokens.set(`mock-${u.name}`, u.name)
          return json(visible(u), 201)
        }
        const u = find(state.users, (x) => x.name === name, `用户 ${name}`)
        Object.assign(u, { role: input.role, disabled: input.disabled, projects: input.projects ?? u.projects, ...(input.password ? { password: input.password, mustChangePassword: true } : {}) })
        return json(visible(u))
      }
      case 'service-accounts': {
        if (method === 'GET') return json(state.accounts)
        if (sub === 'tokens') {
          const a = find(state.accounts, (x) => x.name === name, `服务账号 ${name}`)
          if (method === 'DELETE') {
            a.tokens = a.tokens.filter((t) => t.id !== id)
            return none()
          }
          const { days } = await body<{ days: number }>()
          if (a.tokens.filter((t) => Date.parse(t.expiresAt) > Date.now()).length >= 2) throw new Fail(409, 'conflict', '已经有 2 个令牌在用。先吊销不用的那个，再建新的')
          const t = { id: `st${++nextId}`, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + days * 86_400_000).toISOString() }
          a.tokens.push(t)
          return json({ id: t.id, token: 'ysa-5d1c9b0e4f7a2c8d6e3b1f0a9c8d7e6f', expiresAt: t.expiresAt }, 201)
        }
        if (method === 'DELETE') {
          state.accounts = state.accounts.filter((x) => x.name !== name)
          return none()
        }
        const input = await body<Omit<MockState['accounts'][number], 'tokens' | 'createdAt'>>()
        if (method === 'POST') {
          if ([...state.accounts, ...state.users].some((x) => x.name === input.name)) throw new Fail(409, 'conflict', `名字 ${input.name} 已被一个用户或服务账号占用`)
          const a = { ...input, tokens: [], createdAt: new Date().toISOString() }
          state.accounts.push(a)
          return json(a, 201)
        }
        const a = find(state.accounts, (x) => x.name === name, `服务账号 ${name}`)
        return json(Object.assign(a, { projects: undefined, allProjects: undefined, description: undefined }, input))
      }
      case 'audit-logs': {
        const rows = state.audit.filter((a) => a.actor.includes(q.get('actor') ?? '') && a.object.includes(q.get('object') ?? '') && a.time >= (q.get('since') ?? '') && a.time <= (q.get('until') ?? '9'))
        return q.get('format') === 'csv' ? csv(rows) : json(rows.slice(Number(q.get('offset')) || 0).slice(0, Number(q.get('limit')) || 100), 200, { 'X-Total-Count': String(rows.length) })
      }
      case 'node-tokens':
        return json({ token: 'ynt_8f3k2q9x7m4w', expiresAt: new Date(Date.now() + 3600_000).toISOString(), command: 'docker run -d --name yaihub-node --restart unless-stopped \\\n  --network host --pid host --gpus all --cap-add NET_ADMIN \\\n  -v /var/run/docker.sock:/var/run/docker.sock \\\n  -v /var/lib/yaihub:/var/lib/yaihub \\\n  -v /proc:/host/proc:ro -v /sys:/host/sys:ro \\\n  ghcr.io/yaibest/yaihub-node:0.1.0 --server https://cp.corp:8080 --token ynt_8f3k2q9x7m4w --ca-sha256 9c1f…' }, 201)
      case 'nodes': {
        if (!name) return json(state.nodes)
        const n = find(state.nodes, (x) => x.name === name, `节点 ${name}`)
        if (!sub) {
          if (method === 'DELETE') {
            if (n.devices.some((d) => d.deployment)) throw new Fail(400, 'invalid', '节点上还有副本，请先排空。')
            state.nodes = state.nodes.filter((x) => x !== n)
            return none()
          }
          if (method === 'PUT') {
            const input = await body<{ version: number; pool?: string; labels?: Record<string, string>; dataAddress?: string; settings?: EnvSettings }>()
            sameVersion(n.version, input.version)
            Object.assign(n, { ...input, version: n.version + 1 })
          }
          return json(n)
        }
        if (sub === 'metrics') return json(metrics(Number(q.get('minutes')) || 60, 'node', n.devices.map((d) => `卡 ${d.index}`)))
        if (sub === 'effective-config') return json([
          { key: 'huggingface.tokenSecret', value: 'hf-token', source: 'global' }, { key: 'httpsProxy', value: n.settings?.httpsProxy ?? '', source: n.settings?.httpsProxy ? 'node' : 'default' }, { key: 'imageRewrites', value: 'docker.io/vllm → harbor.corp/vllm', source: 'global' },
          { key: 'cacheHighWatermark', value: '85', source: 'global' }, { key: 'replicaPorts', value: '20000-24999', source: 'default' }, { key: 'standbyCaches', value: '1', source: 'default' },
          ...(q.get('deployment') ? [{ key: 'offline', value: 'false', source: 'deployment' }] : []),
        ])
        if (sub === 'devices' && !id) return json(n.devices)
        if (sub === 'devices' && leaf === 'actions') {
          const d: Device = find(n.devices, (x) => x.uuid === id, '这张加速卡')
          const input = await body<{ action: string; reason?: string }>()
          Object.assign(d, input.action === 'fault' ? { health: 'faulty', manualFault: true, healthReason: input.reason ?? '手动标记' } : { health: 'healthy', manualFault: false, healthReason: undefined })
          return json(d)
        }
        const { action, minutes } = await body<{ action: string; minutes?: number }>()
        if (action !== 'connectivity') need('operator')
        const change: Record<string, Partial<Node>> = {
          cordon: { cordoned: true }, uncordon: { cordoned: false, draining: false, drained: false }, drain: { cordoned: true, draining: true }, maintenance: { state: 'maintenance' }, resume: { state: 'online', cordoned: false },
          connectivity: { connectivityAt: new Date().toISOString() }, acceptance: { busy: '正在运行验收：单机多卡通信' }, comm_test: { busy: '多机通信测试' }, upgrade: { busy: '正在升级节点代理' }, migrate: { migrateAt: new Date().toISOString() },
          wait: { migrateAt: new Date(Math.max(Date.now(), Date.parse(n.migrateAt ?? '') || 0) + (minutes ?? 10) * 60_000).toISOString() },
        }
        Object.assign(n, change[action])
        emit(`node/${n.name}`, `节点操作：${action}`, user.name)
        return json(n)
      }
      case 'models': {
        if (name === 'identify') {
          const ref = await body<{ id: string }>()
          await sleep(options.delay ?? 0)
          if (/private|^\//.test(ref.id)) return json({ warnings: ['读不到 config.json'] })
          const asr = /asr/i.test(ref.id)
          const big = /32B|35B|70B/i.test(ref.id)
          return json({ type: asr ? 'asr' : /tts/i.test(ref.id) ? 'tts' : 'chat', architecture: asr ? 'Qwen3ASRForConditionalGeneration' : 'Qwen3ForCausalLM', sizeBytes: big ? 66e9 : 4e9, attentionHeads: 64, contextLength: 131072, suggestedDevices: big ? 2 : 1, warnings: [], recipe: /Qwen3-32B/i.test(ref.id) ? { name: 'qwen3', title: 'Qwen3', engines: [{ engine: 'vllm', args: ['--reasoning-parser=qwen3'], note: '打开思考内容解析。' }] } : undefined })
        }
        if (!name) {
          if (method === 'GET') return json(state.models)
          const input = await body<{ model: { id: string; source: 'huggingface'; revision?: string }; nodes?: string[]; pin?: boolean }>()
          let m = state.models.find((x) => x.name === input.model.id)
          if (!m) state.models.push((m = { id: `m${++nextId}`, source: input.model.source, name: input.model.id, revision: input.model.revision ?? 'main', caches: [], usedBy: [] }))
          for (const n of input.nodes ?? []) m.caches.push({ modelId: m.id, modelName: m.name, node: n, state: 'queued', use: input.pin ? 'pinned' : 'idle', pinned: input.pin, sizeBytes: m.sizeBytes })
          return json(m, 201)
        }
        const m = find(state.models, (x) => x.id === name, '这个模型版本')
        if (method === 'DELETE') {
          if (m.usedBy?.length) throw new Fail(400, 'invalid', `部署 ${m.usedBy.join('、')} 正在使用它，先删除这些部署。`)
          state.models = state.models.filter((x) => x !== m)
          return none()
        }
        if (sub === 'caches') {
          const c = find(m.caches, (x) => x.node === id, '这份缓存')
          const { action } = await body<{ action: string }>()
          if (action === 'delete') m.caches = m.caches.filter((x) => x !== c)
          else Object.assign(c, { pin: { pinned: true, use: 'pinned' }, unpin: { pinned: false, use: 'idle' }, verify: { state: 'verifying' }, download: { state: 'queued', message: undefined } }[action])
        }
        return json(m)
      }
      case 'engines': {
        if (!name) return json(state.engines)
        if (name === 'refresh') {
          need('admin')
          const { confirm } = await body<{ confirm?: string }>()
          const changes = state.catalog.changes
          if (confirm) state.catalog = { ...state.catalog, updated: true, appliedAt: new Date().toISOString(), released: new Date().toISOString(), changes: [] }
          return json({ digest: 'sha256:51ab', released: new Date().toISOString(), changes, applied: Boolean(confirm) })
        }
        const e = find(state.engines, (x) => x.name === name, `引擎 ${name}`)
        if (!id && method === 'GET') return json(state.versions.filter((v) => v.engine === name))
        if (method === 'POST') {
          const { yaml } = await body<{ yaml: string }>()
          const spec = parse(yaml) as { name: string; image: string; engine: string }
          if (e.versions.includes(spec.name)) throw new Fail(409, 'conflict', `版本 ${spec.name} 已存在。`)
          const v = { engine: e.name, name: spec.name, version: 1, builtin: false, yaml, spec, createdAt: new Date().toISOString() }
          state.versions.push(v)
          e.versions.unshift(v.name)
          return json(v, 201)
        }
        const v = find(state.versions, (x) => x.engine === name && x.name === id, `版本 ${id}`)
        if (method === 'DELETE') {
          state.versions = state.versions.filter((x) => x !== v)
          e.versions = e.versions.filter((x) => x !== id)
          return none()
        }
        if (method === 'PUT') {
          const input = await body<{ yaml: string; version?: number }>()
          sameVersion(v.version, input.version)
          Object.assign(v, { yaml: input.yaml, spec: parse(input.yaml), version: v.version + 1 })
        }
        return json(v)
      }
      case 'hub':
        await sleep(options.delay ?? 0)
        return json(searchHub(q))
      case 'presets': {
        if (method === 'GET') return json([...PRESETS, ...state.presets])
        need('operator')
        if (method === 'DELETE') {
          state.presets = state.presets.filter((p) => p.name !== name)
          return none()
        }
        const input = await body<{ name: string; project?: string; version?: number; spec: Partial<Preset> & Pick<Preset, 'values'> }>()
        const old = state.presets.find((p) => p.name === (name || input.name))
        if (old && method === 'POST') throw new Fail(409, 'conflict', `预设 ${input.name} 已存在`)
        if (old) sameVersion(old.version ?? 0, input.version)
        const next: Preset = { title: input.name, description: '', concurrency: 4, ...input.spec, name: input.name, project: old?.project ?? input.project ?? 'default', version: (old?.version ?? 0) + 1, createdBy: user.name }
        state.presets = [...state.presets.filter((p) => p !== old), next]
        return json(next, method === 'POST' ? 201 : 200)
      }
      case 'deployments': {
        if (name === 'recommend') {
          need('operator')
          await sleep(options.delay ?? 0)
          const input = await body<RecommendInput>()
          if (input.command && !/vllm serve [\w.-]+\/[\w.-]+/.test(input.command)) throw new Fail(400, 'invalid', '没有认出引擎。支持 vllm serve')
          return json(recommend(input, state.deployments.map((d) => d.name), [...PRESETS, ...state.presets]))
        }
        if (name === 'import-command') {
          need('operator')
          const { command } = await body<{ command: string }>()
          const model = /vllm serve ([\w.-]+\/[\w.-]+)/.exec(command)?.[1]
          if (!model) throw new Fail(400, 'invalid', '没有认出引擎。支持 vllm serve')
          return json({
            input: { name: 'imported', project: 'default', replicas: 1, spec: { model: { source: 'huggingface', id: model }, engine: 'vllm', engineVersion: 'v0.35.0', resources: { layout: { tp: 2 } }, args: ['--max-model-len=8192', '--mine'], env: { OMP_NUM_THREADS: '4' } } },
            service: 'chat', notes: command.includes('HF_TOKEN') ? ['HF_TOKEN 是密钥，没有带过来。请先存成凭据再引用'] : [],
          })
        }
        if (name === 'preview') {
          await sleep(options.delay ?? 0)
          return json(preview(await body()))
        }
        if (!name) {
          if (method === 'GET') return json(state.deployments)
          const input = await body<DeploymentInput>()
          if (state.deployments.some((d) => d.name === input.name)) throw new Fail(409, 'conflict', `部署 ${input.name} 已存在，请换一个名字。`)
          if (input.spec.resources?.memoryBudget && input.spec.engine !== 'vllm' && !input.confirmShared) throw new Fail(409, 'confirm_required', `引擎版本 ${input.spec.engine} ${input.spec.engineVersion} 无法限制显存，和其他副本共享一张卡有风险。`)
          const plan = preview(input)
          const d: Deployment = { project: input.project ?? 'default', autoscale: input.autoscale?.max ? input.autoscale : undefined, priority: input.priority ?? 0, warmStandby: input.warmStandby ?? 0, maxInflight: input.maxInflight ?? 0, name: input.name, version: 1, replicas: input.replicas ?? (input.autoscale?.max ? input.autoscale.min : 1), ready: 0, revision: 1, state: plan.waiting ? 'waiting' : 'starting', message: plan.waiting, color: state.deployments.length + 1, kind: 'chat', spec: input.spec, services: [], createdAt: new Date().toISOString() }
          state.deployments.push(d)
          state.revisions[d.name] = [{ number: 1, spec: d.spec, image: d.spec.image ?? 'vllm@sha256:0000', createdAt: d.createdAt ?? '', createdBy: user.name }]
          plan.placements.forEach((p, i) => state.replicas.push({ id: `${d.name}-r${i + 1}`, deployment: d.name, index: i + 1, revision: 1, state: 'starting', members: [{ rank: 0, node: p.node, devices: [], deviceIndexes: p.devices, phase: 'prepare_model', progress: 0.18 }] }))
          emit(`deployment/${d.name}`, '已创建部署', user.name)
          return json(d, 201)
        }
        const d = find(state.deployments, (x) => x.name === name, `部署 ${name}`)
        const own = state.replicas.filter((r) => r.deployment === name)
        if (sub === 'replicas') {
          if (method === 'GET') return json(own)
          const r = find(own, (x) => x.id === id, '这个副本')
          Object.assign(r, { state: 'starting', readyAt: undefined })
          Object.assign(r.members[0] ?? {}, { phase: 'create', progress: 0 })
          return none()
        }
        if (sub === 'capacity') return json(capacity(d, Number(q.get('target')) || undefined))
        if (sub === 'metrics') return json(metrics(Number(q.get('minutes')) || 60, 'deployment', own.filter((r) => r.state === 'running').map((r) => `副本 #${r.index}`)))
        if (sub === 'revisions') {
          const list = state.revisions[name] ?? []
          if (id !== 'diff') return json(list)
          const spec = (n: string | null) => find(list, (r) => r.number === Number(n), '这份修订').spec
          return json(diff(spec(q.get('from')), spec(q.get('to'))))
        }
        if (sub === 'actions') {
          const input = await body<{ action: string; replicas?: number; revision?: number; allowDowntime?: boolean }>()
          if (input.action === 'scale' && d.autoscale) throw new Fail(409, 'conflict', `部署 ${name} 打开了自动扩缩，副本数由平台调整。要改就改上下限，或先关掉它。`)
          if (input.action === 'scale') Object.assign(d, { replicas: input.replicas })
          if (input.action === 'stop') {
            Object.assign(d, { stopped: true, state: 'stopped', ready: 0, warmReady: 0, rollout: undefined, message: undefined, nearLimit: false, nearLimitReason: undefined, headroom: undefined })
            state.replicas = state.replicas.filter((r) => r.deployment !== name)
            for (const card of state.nodes.flatMap((n) => n.devices)) if (card.deployment === name) Object.assign(card, { deployment: undefined, replica: undefined, memoryUsedBytes: 0 })
          }
          if (input.action === 'start') Object.assign(d, { stopped: false, state: 'starting', replicas: Math.max(1, d.replicas) })
          if (input.action === 'rollback') revise(d, find(state.revisions[name] ?? [], (r) => r.number === input.revision, '这份修订').spec, user.name, input.allowDowntime)
          if (input.action === 'retry') revise(d, d.spec, user.name, true)
          if (input.action === 'allowDowntime' && d.rollout) d.rollout.blocked = undefined
          d.version++
          return json(d)
        }
        if (method === 'DELETE') {
          state.deployments = state.deployments.filter((x) => x !== d)
          state.replicas = state.replicas.filter((r) => r.deployment !== name)
          for (const card of state.nodes.flatMap((n) => n.devices)) if (card.deployment === name) Object.assign(card, { deployment: undefined, replica: undefined, memoryUsedBytes: 0 })
          return none()
        }
        if (method === 'PUT') {
          const input = await body<DeploymentInput>()
          sameVersion(d.version, input.version)
          if (input.autoscale) d.autoscale = input.autoscale.max ? input.autoscale : undefined
          if (!d.autoscale) d.autoscaling = undefined
          d.replicas = input.replicas ?? d.replicas
          if (d.autoscale) d.replicas = Math.min(d.autoscale.max, Math.max(d.autoscale.min, d.replicas))
          d.maxInflight = input.maxInflight ?? d.maxInflight
          if (JSON.stringify(d.spec) !== JSON.stringify(input.spec)) revise(d, input.spec, user.name, input.allowDowntime)
          d.version++
        }
        return json(d)
      }
      case 'services': {
        // 使用者看不到服务由哪些部署提供
        const trim = (s: Service): Service => {
          const external = [...s.spec.targets, ...(s.spec.fallback ?? [])].some((t) => t.external) || undefined
          return plain ? { name: s.name, project: s.project, version: s.version, spec: { targets: [], price: s.spec.price }, state: s.state, external, kind: s.kind, vision: s.vision } : { ...s, external }
        }
        if (!name && method === 'GET') return json(state.services.filter((s) => !plain || sees(s.project)).map(trim))
        if (method === 'DELETE') {
          state.services = state.services.filter((s) => s.name !== name)
          return none()
        }
        if (method === 'GET') return json(trim(find(state.services, (s) => s.name === name && (!plain || sees(s.project)), `服务 ${name}`)))
        const input = await body<Pick<MockState['services'][number], 'name' | 'spec' | 'project'> & { version?: number }>()
        if (method === 'POST') {
          if (state.services.some((s) => s.name === input.name)) throw new Fail(409, 'conflict', `服务 ${input.name} 已存在。`)
          const s = { name: input.name, project: input.project ?? 'default', spec: input.spec, version: 1, state: 'unavailable' as const, readyReplicas: 0, kind: 'chat', balancing: '最少在途请求' }
          state.services.push(s)
          return json(s, 201)
        }
        const s = find(state.services, (x) => x.name === name, `服务 ${name}`)
        sameVersion(s.version, input.version)
        Object.assign(s, { spec: input.spec, version: s.version + 1 })
        return json(s)
      }
      case 'api-keys': {
        const own = (project = '') => {
          if (!manages(project)) throw new Fail(403, 'forbidden', `需要是项目 ${project} 的项目管理员`)
        }
        if (method === 'GET') return json(state.keys.filter((k) => (plain ? manages(k.project) : sees(k.project))))
        if (name) own(find(state.keys, (k) => k.id === name, '这个密钥').project)
        if (method === 'DELETE') {
          Object.assign(find(state.keys, (k) => k.id === name, '这个密钥'), { revoked: true })
          return none()
        }
        const input = await body<Partial<MockState['keys'][number]> & { name: string }>()
        if (method === 'PUT') {
          const k = find(state.keys, (x) => x.id === name, '这个密钥')
          sameVersion(k.version, input.version)
          return json(Object.assign(k, input, { quotaUsed: usedOf(input.quota, k.quotaUsed), version: k.version + 1 }))
        }
        own(input.project)
        const k = { ...input, quotaUsed: usedOf(input.quota), id: `k${++nextId}`, prefix: 'yk_5d1c', version: 1, createdAt: new Date().toISOString(), requestsToday: 0 }
        state.keys.push(k)
        return json({ key: 'yk_5d1c9b0e4f7a2c8d6e3b1f0a9c8d7e6f', apiKey: k }, 201)
      }
      case 'secrets': {
        if (method === 'GET') return json(state.secrets)
        if (method === 'DELETE') {
          state.secrets = state.secrets.filter((s) => s.name !== name)
          return none()
        }
        const { value: _value, ...input } = await body<MockState['secrets'][number] & { value: string }>()
        const old = state.secrets.find((s) => s.name === name)
        const next = { ...old, ...input, name, version: (old?.version ?? 0) + 1, updatedAt: new Date().toISOString() }
        state.secrets = [...state.secrets.filter((s) => s !== old), next]
        return json(next)
      }
      case 'projects': {
        if (method === 'GET') {
          const seen = state.projects.filter((p) => sees(p.name))
          const trim = (p: Project): Project => (!plain ? p : { ...p, deviceQuota: 0, devicesUsed: 0, pools: [], deployments: undefined, secrets: undefined, ...(manages(p.name) ? {} : { limits: undefined, members: [], apiKeys: undefined, services: undefined, quota: undefined, quotaUsed: undefined, personQuota: undefined }) })
          return json(name ? trim(projectView(find(seen, (p) => p.name === name, `项目 ${name}`))) : seen.map((p) => trim(projectView(p))))
        }
        if (sub === 'members') {
          if (!manages(name)) throw new Fail(403, 'forbidden', `需要是项目 ${name} 的项目管理员`)
          const u = find(state.users, (x) => x.name === id, `用户 ${id}`)
          const without = (list: string[] | undefined) => (list ?? []).filter((p) => p !== name)
          if (method === 'DELETE') {
            Object.assign(u, { projects: without(u.projects), adminProjects: without(u.adminProjects), suspended: without(u.suspended) })
            return none()
          }
          const input = await body<{ admin?: boolean; disabled?: boolean; quota?: Quota }>()
          state.people[`${name}/${id}`] = { used: state.people[`${name}/${id}`]?.used ?? 0, quota: input.quota }
          Object.assign(u, { projects: [...without(u.projects), name], adminProjects: [...without(u.adminProjects), ...(input.admin ? [name] : [])], suspended: [...without(u.suspended), ...(input.disabled ? [name] : [])] })
          return json(projectView(find(state.projects, (p) => p.name === name, `项目 ${name}`)))
        }
        if (sub === 'person-quota') {
          if (!manages(name)) throw new Fail(403, 'forbidden', `需要是项目 ${name} 的项目管理员`)
          const p = find(state.projects, (x) => x.name === name, `项目 ${name}`)
          p.personQuota = await body<Quota>()
          return json(projectView(p))
        }
        if (sub === 'self-service') {
          if (!manages(name)) throw new Fail(403, 'forbidden', `需要是项目 ${name} 的项目管理员`)
          const p = find(state.projects, (x) => x.name === name, `项目 ${name}`)
          p.selfService = (await body<{ keys: boolean }>()).keys
          return json(projectView(p))
        }
        if (method === 'DELETE') {
          state.projects = state.projects.filter((p) => p.name !== name)
          return none()
        }
        if (sub === 'move') {
          const input = await body<Record<string, string[]>>()
          const lists = { deployments: state.deployments, services: state.services, secrets: state.secrets, voices: state.voices } as Record<string, { name: string; project?: string }[]>
          for (const [kind, items] of Object.entries(lists)) for (const x of items) if (input[kind]?.includes(x.name)) x.project = name
          for (const k of state.keys) if (input.apiKeys?.includes(k.id)) k.project = name
          return json(projectView(find(state.projects, (p) => p.name === name, `项目 ${name}`)))
        }
        const { members, ...input } = await body<Omit<MockState['projects'][number], 'version'> & { version?: number; members?: string[] }>()
        const old = state.projects.find((p) => p.name === (name || input.name))
        if (method === 'POST' && old) throw new Fail(409, 'conflict', `项目 ${input.name} 已存在。`)
        if (old) sameVersion(old.version, input.version)
        const next = { ...old, ...input, quotaUsed: usedOf(input.quota, old?.quotaUsed), version: (old?.version ?? 0) + 1 }
        state.projects = [...state.projects.filter((p) => p !== old), next]
        for (const u of state.users) u.projects = [...(u.projects ?? []).filter((p) => p !== next.name), ...(members?.includes(u.name) ? [next.name] : [])]
        return json(projectView(next), method === 'POST' ? 201 : 200)
      }
      case 'external-providers': {
        const view = (p: MockState['externals'][number]) => ({
          ...p, spec: { ...p.spec, projects: p.spec.projects?.filter(sees) }, services: state.services.filter((s) => [...s.spec.targets, ...(s.spec.fallback ?? [])].some((t) => t.external === p.name)).map((s) => s.name),
        })
        if (method === 'GET') return json(state.externals.filter((p) => user.role === 'admin' || p.spec.projects?.some(sees)).map(view))
        const old = state.externals.find((p) => p.name === name)
        if (method === 'DELETE') {
          const users = old ? view(old).services : []
          if (users.length) throw new Fail(409, 'conflict', `服务 ${users.join('、')} 还在用外部来源 ${name}，请先改服务`)
          state.externals = state.externals.filter((p) => p !== old)
          return none()
        }
        const input = await body<Schemas['ExternalProviderInput']>()
        if (method === 'POST' && state.externals.some((p) => p.name === input.name)) throw new Fail(409, 'conflict', `外部来源 ${input.name} 已存在`)
        if (old) sameVersion(old.version, input.version)
        const next = { state: 'available' as const, used: { tokens: 0, requests: 0, images: 0, resetsAt: new Date(Date.now() + 86400_000).toISOString() }, createdAt: new Date().toISOString(), ...old, name: input.name, spec: input.spec, version: (old?.version ?? 0) + 1 }
        state.externals = [...state.externals.filter((p) => p !== old), next]
        return json(view(next), method === 'POST' ? 201 : 200)
      }
      case 'pools': {
        if (method === 'GET') return json(name ? poolView(find(state.pools, (p) => p.name === name, `资源池 ${name}`)) : state.pools.map(poolView))
        if (method === 'DELETE') {
          state.pools = state.pools.filter((p) => p.name !== name)
          return none()
        }
        const input = await body<Omit<MockState['pools'][number], 'version'> & { version?: number }>()
        const old = state.pools.find((p) => p.name === (name || input.name))
        if (old) sameVersion(old.version, input.version)
        const next = { ...old, ...input, version: (old?.version ?? 0) + 1 }
        state.pools = [...state.pools.filter((p) => p !== old), next]
        return json(poolView(next), method === 'POST' ? 201 : 200)
      }
      case 'voices': {
        if (sub === 'audio') return new Response(wavTone(), { headers: { 'Content-Type': 'audio/wav' } })
        if (method === 'GET') return json(name ? find(state.voices, (v) => v.name === name, `音色 ${name}`) : state.voices)
        if (method === 'DELETE') {
          state.voices = state.voices.filter((v) => v.name !== name)
          return none()
        }
        const form = await req.formData()
        const text = (key: string) => { const v = form.get(key); return typeof v === 'string' ? v : '' }
        const file = form.get('audio')
        const v: Voice = { name: text('name'), project: text('project') || 'default', consent: text('consent'), text: text('text'), description: text('description'), services: text('services').split(',').filter(Boolean), contentType: 'audio/wav', sizeBytes: file instanceof Blob ? file.size : 0, uploadedBy: user.name, createdAt: new Date().toISOString() }
        state.voices = [...state.voices.filter((x) => x.name !== v.name), v]
        return json(v, 201)
      }
      case 'benchmarks': {
        if (method === 'GET' && !name) return json(state.benchmarks.filter((b) => (q.get('deployment') ?? b.deployment) === b.deployment).map((b) => ({ ...b, timeline: undefined })))
        if (method === 'POST' && !name) {
          const input = await body<BenchmarkInput>()
          const s = state.services.find((x) => x.name === input.service)
          if (s && !input.confirm) throw new Fail(409, 'confirm_required', `压测会和服务 ${s.name} 的线上请求抢资源，线上的延迟会变高。确认要继续吗？`)
          const b: Benchmark = { id: `b${++nextId}`, project: 'default', deployment: input.deployment, service: input.service, type: s?.kind ?? 'chat', mode: input.mode, input, slo: input.slo, state: 'running', message: '正在压第 1 档：并发 1', shape: '合成 1024 → 256', levels: [], createdBy: user.name, createdAt: new Date().toISOString() }
          state.benchmarks.unshift(b)
          return json(b, 201)
        }
        const b = find(state.benchmarks, (x) => x.id === name, '这次压测')
        if (method === 'DELETE') {
          state.benchmarks = state.benchmarks.filter((x) => x !== b)
          return none()
        }
        if (sub === 'cancel') b.state = 'cancelled'
        return json(b)
      }
      case 'tunings': {
        if (method === 'GET' && !name) return json(state.tunings.filter((t) => (q.get('deployment') ?? t.deployment) === t.deployment))
        if (method === 'POST' && !name) {
          const input = await body<TuningInput>()
          const d = find(state.deployments, (x) => x.name === input.deployment, `部署 ${input.deployment}`)
          const given = input.candidates ?? [{ title: '现在的配置', values: {} }, { title: '最大并发请求 16', values: { max_concurrency: '16' } }, { title: '最大并发请求 256', values: { max_concurrency: '256' } }, { title: '单批 token 数 16384', values: { batch_tokens: '16384' } }]
          const t: Tuning = {
            id: `t${++nextId}`, project: d.project, deployment: d.name, revision: d.revision, state: 'pending', warnings: [], slo: [{ metric: 'ttft', max: 1000 }], estimatedMinutes: given.length * 9, placement: { node: 'gpu-02', devices: [2, 3] }, createdBy: user.name, createdAt: new Date().toISOString(),
            message: d.state === 'waiting' ? '现在不能开始：需要 2 张同节点、同型号的加速卡，当前最多 0 张空闲' : undefined,
            candidates: given.map((c) => ({ title: c.title ?? '', values: c.values, args: [...(d.spec.args ?? []), ...Object.values(c.values)], state: 'pending' })),
          }
          if (input.dryRun) return json(t, 201)
          const [first] = t.candidates
          if (first) first.state = 'starting'
          Object.assign(t, { state: 'running', message: `第 1 组，共 ${given.length} 组：现在的配置`, startedAt: t.createdAt })
          state.tunings.unshift(t)
          return json(t, 201)
        }
        const t = find(state.tunings, (x) => x.id === name, '这次调优')
        if (method === 'DELETE') {
          state.tunings = state.tunings.filter((x) => x !== t)
          return none()
        }
        if (sub === 'cancel') {
          Object.assign(t, { state: 'cancelled', message: '已取消', finishedAt: new Date().toISOString() })
          for (const c of t.candidates) if (c.state !== 'done' && c.state !== 'failed') c.state = 'skipped'
        }
        if (sub === 'apply') {
          const d = find(state.deployments, (x) => x.name === t.deployment, `部署 ${t.deployment}`)
          if (d.revision !== t.revision) throw new Fail(409, 'conflict', `部署 ${d.name} 在调优之后又改过，请重新调优`)
          d.spec.args = t.candidates[(await body<{ index: number }>()).index]?.args
          d.revision++
          return json(d)
        }
        return json(t)
      }
      case 'node-upgrades': {
        if (method === 'GET') return json(state.upgrades)
        if (sub === 'actions') {
          const u = find(state.upgrades, (x) => x.id === name, '这次升级')
          const { action } = await body<{ action: string }>()
          u.state = action === 'continue' ? 'rolling' : 'cancelled'
          return json(u)
        }
        const input = await body<{ image: string; nodes?: string[]; canary?: string[] }>()
        const at = new Date().toISOString()
        const u: MockState['upgrades'][number] = { id: `u${++nextId}`, image: input.image, state: 'canary', createdAt: at, updatedAt: at, nodes: (input.nodes ?? []).map((n) => ({ node: n, canary: input.canary?.includes(n) ?? false, state: 'pending' })) }
        state.upgrades.unshift(u)
        return json(u, 201)
      }
      case 'catalog': return json(state.catalog)
      case 'recipes': {
        if (id === 'import') {
          need('admin')
          state.recipes = { ...state.recipes, snapshot: undefined, updatedAt: new Date().toISOString(), changed: 0, problem: undefined }
        } else if (method === 'POST') {
          need('operator')
          state.recipes = { ...state.recipes, snapshot: undefined, updatedAt: new Date().toISOString(), checkedAt: new Date().toISOString(), changed: 3, problem: undefined }
        }
        return json({ ...state.recipes, enabled: !state.settings.recipesOff, source: state.settings.recipesUrl ?? state.recipes.source })
      }
      case 'gateways': {
        if (method === 'DELETE') {
          const g = find(state.gateways, (x) => x.id === name, `网关 ${name}`)
          if (g.online) throw new Fail(409, 'conflict', `网关 ${name} 还连着。先停掉它，正常退出的网关会自动从这里消失`)
          state.gateways = state.gateways.filter((x) => x !== g)
          return none()
        }
        return json(state.gateways)
      }
      case 'settings': {
        if (name === 'deliveries') return json([{ target: 'channel', name: '值班群', pending: 0 }, { target: 'channel', name: '工单', pending: 3, failed: 1, lastError: '对方返回 HTTP 500' }, { target: 'logSink', name: '公司日志', pending: 12 }])
        if (name === 'test') {
          const { target } = await body<{ target: string }>()
          return json([{ name: target === 'channel' ? '发送测试消息' : '连接', ok: true, message: '对方已收到' } satisfies CheckResult])
        }
        if (method === 'PUT') {
          const input = await body<MockState['settings']>()
          sameVersion(state.settings.version, input.version)
          state.settings = { ...input, version: input.version + 1 }
        }
        return json(state.settings)
      }
      case 'backup': {
        if (method === 'POST') {
          if (!state.settings.backup?.publicKey) throw new Fail(400, 'invalid', '请先设置公钥和存放的位置')
          state.backup = { ...state.backup, running: true }
          setTimeout(() => {
            state.backup = { ...state.backup, running: false, lastAt: new Date().toISOString(), error: undefined, errorAt: undefined }
          }, 1500)
        }
        return json(state.backup)
      }
      case 'events': {
        if (q.get('watch') !== 'true') return json(state.events)
        let own: ReadableStreamDefaultController<Uint8Array> | undefined
        return new Response(new ReadableStream<Uint8Array>({
          start(controller) {
            own = controller
            watchers.add(controller)
            controller.enqueue(encoder.encode(': ok\n\n'))
          },
          cancel() {
            if (own) watchers.delete(own)
          },
        }), { headers: { 'Content-Type': 'text/event-stream' } })
      }
      case 'requests': {
        const eq = (key: string, value = '') => !q.get(key) || q.get(key) === value
        const rows = state.requests.filter((r) => mine(r) && eq('user', r.user) && eq('id', r.id) && eq('kind', r.code ? 'failed' : 'slow') && eq('key', r.key) && eq('service', r.service) && eq('project', r.project) && (q.get('id') || r.time >= (q.get('since') ?? '')))
        return json({ items: rows.slice(Number(q.get('offset')) || 0).slice(0, Number(q.get('limit')) || 100), total: rows.length, ...(q.get('id') ? {} : { omittedFailed: 4120, omittedSlow: 0 }) })
      }
      case 'usage':
        if (plain && q.get('groupBy')?.includes('target')) throw new Fail(403, 'forbidden', '使用者看不到部署，不能按部署汇总')
        return q.get('format') === 'csv' ? csv(usage(q, mine)) : json(usage(q, mine).slice(0, Number(q.get('limit')) || undefined), 200, { 'X-Total-Count': String(usage(q, mine).length) })
      default:
        throw new Fail(404, 'not_found', '没有这个接口。')
    }
  }

  return {
    state,
    authorized: (token) => tokens.has(token),
    handle: async (req) => {
      for (const n of state.nodes) if (n.state !== 'lost') n.lastSeen = new Date(Date.now() - 2000).toISOString()
      try {
        return await route(req)
      } catch (error) {
        if (error instanceof Fail) return json({ code: error.code, message: error.message }, error.status)
        return json({ code: 'internal', message: error instanceof Error ? error.message : String(error) }, 500)
      }
    },
    logs: (deployment, replica) => {
      const base = Date.now() - 60_000
      return state.replicas.filter((r) => r.deployment === deployment && (!replica || r.id === replica)).flatMap((r) => {
        const lines = r.diagnosis?.log ?? [
          'INFO [api_server.py] Starting server', 'INFO [launcher.py] Model loaded, server is ready', 'WARNING [kv_cache_utils.py] KV cache usage above 90%',
          ...Array.from({ length: 24 }, (_, i) => `INFO [loggers.py] Avg prompt throughput: ${3000 + i * 13}.4 tokens/s, Avg generation throughput: ${810 + i}.6 tokens/s, Running: ${10 + (i % 5)} reqs, Waiting: ${i % 3} reqs`),
        ]
        return lines.map((text, i) => ({ replica: r.id, member: 0, time: new Date(base + i * 1000).toISOString().slice(11, 23), text }))
      })
    },
  }
}
