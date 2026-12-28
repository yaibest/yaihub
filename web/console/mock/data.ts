// SPDX-License-Identifier: Apache-2.0
// 开发和测试用的假数据：正常、失败、失联、滚动更新、等待资源都有。
import type {
  ApiKey, AuditLog, DirectoryCheck, RequestLog, Benchmark, BenchmarkLevel, CacheEntry, Deployment, Device, Engine, EngineVersion, ExternalProvider, GlobalSettings, ModelVersion, Node, NodeUpgrade,
  PlatformEvent, Pool, Project, Replica, Revision, Secret, Service, ServiceAccount, User, Voice,
  BackupStatus, CatalogStatus, Gateway, Preset, Quota, Tuning, UpstreamRecipes,
} from '../src/api/types.ts'
import { PARAMS } from './deploy.ts'

const GiB = 2 ** 30
const GB = 1e9
const sha = (seed: string, length = 64): string => {
  let h = 2166136261
  let out = ''
  for (let i = 0; out.length < length; i++) {
    for (const c of seed + i) h = Math.imul(h ^ c.charCodeAt(0), 16777619) >>> 0
    out += h.toString(16).padStart(8, '0')
  }
  return out.slice(0, length)
}

/** 下一次重新开始算的时间，按浏览器时区。 */
export const resetOf = (period: 'day' | 'month' | undefined): string => {
  const d = new Date()
  return (period === 'day' ? new Date(d.getFullYear(), d.getMonth(), d.getDate() + 1) : new Date(d.getFullYear(), d.getMonth() + 1, 1)).toISOString()
}

export interface MockState {
  users: (User & { password: string; /** 在哪些项目里停用了 */ suspended?: string[] })[]
  accounts: ServiceAccount[]
  nodes: Node[]
  deployments: Deployment[]
  replicas: Replica[]
  revisions: Record<string, Revision[]>
  services: Service[]
  models: ModelVersion[]
  engines: Engine[]
  versions: EngineVersion[]
  keys: ApiKey[]
  secrets: Secret[]
  settings: GlobalSettings
  backup: BackupStatus
  gateways: Gateway[]
  /** 每个人在项目里用了多少和单独定的额度，键是“项目/名字”。 */
  people: Record<string, { used: number; quota?: Quota }>
  directory: DirectoryCheck
  audit: AuditLog[]
  requests: RequestLog[]
  events: PlatformEvent[]
  /** 用量由请求时现算；成员由用户的 projects 得出。 */
  projects: Omit<Project, 'devicesUsed' | 'members'>[]
  externals: Omit<ExternalProvider, 'services'>[]
  pools: Omit<Pool, 'nodes' | 'devices' | 'devicesUsed' | 'projects'>[]
  voices: Voice[]
  presets: Preset[]
  recipes: UpstreamRecipes
  catalog: CatalogStatus
  benchmarks: Benchmark[]
  tunings: Tuning[]
  upgrades: NodeUpgrade[]
}

const vllmYaml = (v: string) => `# SPDX-License-Identifier: Apache-2.0
kind: EngineVersion
engine: vllm
name: ${v}
image: vllm/vllm-openai:${v}   # 换版本通常只改这一行
requires:
  cuda: "12.9"
args:
  - --model={{model_path}}
  - --served-model-name={{served_name}}
  - --host={{bind_addr}}
  - --port={{port}}
  - --api-key={{api_key}}
layout_args:
  tp: --tensor-parallel-size={{tp}}
  pp: --pipeline-parallel-size={{pp}}
  dp: --data-parallel-size={{dp}}
shm_size: 16Gi
ready:
  http: /health
  timeout: 10m
endpoints: [chat, completions, embeddings, rerank, transcriptions]
devices: [nvidia]
`
const yamlFor = (engine: string, v: string, image: string) =>
  `kind: EngineVersion\nengine: ${engine}\nname: ${v}\nimage: ${image}\nargs:\n  - --port={{port}}\nready:\n  http: /health\ndevices: [nvidia]\n`

export function createState(now = Date.now()): MockState {
  const at = (secondsAgo: number) => new Date(now - secondsAgo * 1000).toISOString()
  const [resetsAt, tomorrow] = [resetOf('month'), resetOf('day')]

  const devices = (node: string, count: number, model: string, memory: number): Device[] =>
    Array.from({ length: count }, (_, index) => ({
      uuid: `GPU-${sha(node + index, 12)}`, index, vendor: 'nvidia', model, memoryBytes: memory * GiB, pciAddress: `0000:${(16 + index * 8).toString(16)}:00.0`,
      computeCapability: memory === 80 ? '9.0' : '8.0', numaNode: index < count / 2 ? 0 : 1, health: 'healthy', memoryUsedBytes: 0.4 * GiB, utilization: 0, temperature: 31 + index, powerWatts: 72,
    }))
  const node = (i: number, count: number, model: string, memory: number, labels: Record<string, string>, extra: Partial<Node> = {}): Node => {
    const name = `gpu-0${i}`
    const list = devices(name, count, model, memory)
    return {
      name, version: 3, pool: memory === 80 ? 'prod' : 'default', state: 'online', cordoned: false, labels, dataAddress: `10.0.1.1${i}`, agentVersion: '0.1.0', lastSeen: at(2), createdAt: at(86400 * 40), devices: list,
      inventory: {
        hostname: `${name}.corp`, cpuModel: 'Intel Xeon Platinum 8480+', cpuCores: 112, memoryBytes: 1024 * GiB, os: 'Ubuntu 24.04.3 LTS', kernel: '6.8.0-64-generic', arch: 'x86_64',
        dockerVersion: '28.3.2', toolkitVersion: '1.18.0', fabricManager: count === 8 ? '运行中' : '不需要', driverVersion: '580.65.06', maxCuda: '13.0', clockSkewMs: 12,
        numaNodes: [{ id: 0, cpus: '0-55', memoryBytes: 512 * GiB }, { id: 1, cpus: '56-111', memoryBytes: 512 * GiB }],
        nics: [{ name: 'ens1f0', addresses: [`10.0.1.1${i}`], speedMbps: 25000, type: 'ethernet', numaNode: 0 }, { name: 'ibs2', addresses: [`10.10.1.1${i}`], speedMbps: 400000, type: 'infiniband', rdmaDevice: 'mlx5_0', numaNode: 1 }],
        disk: { path: '/var/lib/yaihub', fsType: 'xfs', totalBytes: 3840 * GB, freeBytes: (2100 - i * 210) * GB, readMBps: i === 3 ? undefined : 6820 },
        deviceLinks: list.flatMap((a, x) => list.slice(x + 1).map((b) => ({ a: a.uuid, b: b.uuid, type: memory === 80 ? ('nvlink' as const) : a.numaNode === b.numaNode ? ('host' as const) : ('system' as const) }))),
      },
      images: [{ ref: 'vllm/vllm-openai@sha256:' + sha('v35'), sizeBytes: 14.2 * GB, inUse: true }, { ref: 'lmsysorg/sglang:v0.9.8', sizeBytes: 12.8 * GB, inUse: false, lastUsedAt: at(86400 * 12) }],
      connectivityAt: at(3600),
      connectivity: [
        { name: '控制面', target: 'cp.corp:8080', ok: true, message: 'TLS 正常', value: 0.4, unit: 'ms' },
        { name: '网关到本节点', target: `10.0.1.1${i}:20000`, ok: true, message: '网关可以访问副本端口' },
        { name: '镜像仓库', target: 'docker.io', ok: i !== 2, message: i === 2 ? '连接超时（10 秒）' : '可以访问', fix: i === 2 ? '配置 HTTPS 代理，或在“设置 → 环境配置”里把 docker.io 改写到内部镜像仓库。' : undefined },
        { name: '模型源', target: 'huggingface.co', ok: true, message: '可以访问', value: 88.5, unit: 'MB/秒' },
      ],
      ...(i === 3 ? {} : {
        acceptanceAt: at(86400 * 9),
        acceptance: [
          { name: '加速卡健康', ok: true, message: `${count} 张卡全部通过` },
          { name: '单机多卡通信', ok: true, message: 'all_reduce 带宽', value: 381.4, unit: 'GB/秒' },
          { name: '磁盘', ok: true, message: '顺序读', value: 6820, unit: 'MB/秒' },
          { name: '网络', ok: false, message: '到模型源的带宽低于预期', fix: '检查出口带宽限速，或配置镜像站。', value: 21.3, unit: 'MB/秒' },
        ],
      }),
      settings: i === 2 ? { httpsProxy: 'http://proxy.corp:3128' } : {},
      ...extra,
    }
  }
  const nodes = [
    node(1, 8, 'NVIDIA H100 80GB HBM3', 80, { zone: 'a', pool: 'prod' }),
    node(2, 8, 'NVIDIA H100 80GB HBM3', 80, { zone: 'a', pool: 'prod' }),
    node(3, 8, 'NVIDIA H100 80GB HBM3', 80, { zone: 'b', pool: 'prod' }),
    node(4, 4, 'NVIDIA A100-SXM4-40GB', 40, { zone: 'b' }),
    node(5, 8, 'NVIDIA H100 80GB HBM3', 80, { zone: 'b', pool: 'prod' }, { state: 'lost', lastSeen: at(52), migrateAt: new Date(now + 68_000).toISOString() }),
    node(6, 4, 'NVIDIA A100-SXM4-40GB', 40, { zone: 'c' }, { state: 'maintenance', cordoned: true, drained: true }),
  ]
  const faulty = nodes[5]?.devices[2]
  if (faulty) Object.assign(faulty, { health: 'faulty', healthReason: 'Xid 79：加速卡从总线上掉线', manualFault: true })
  const degraded = nodes[3]?.devices[3]
  if (degraded) Object.assign(degraded, { health: 'degraded', healthReason: '可纠正的 ECC 错误 24 小时内增加 1,204 次' })

  const spec = (id: string, engine: string, engineVersion: string, tp: number, args: string[] = []): Deployment['spec'] => ({
    model: { source: 'huggingface', id, revision: sha(id, 40) }, engine, engineVersion, resources: { layout: { tp } }, args,
  })
  const dep = (color: number, name: string, kind: string | undefined, state: Deployment['state'], replicas: number, ready: number, s: Deployment['spec'], extra: Partial<Deployment> = {}): Deployment => ({
    name, project: ['asr', 'tts'].includes(kind ?? '') ? 'speech' : 'default', version: 5, replicas, ready, revision: 1, state, color, kind, spec: s, services: [name], coldStartSeconds: 184, createdAt: at(86400 * (30 - color * 3)), updatedAt: at(3600 * color), ...extra,
  })
  const deployments: Deployment[] = [
    dep(1, 'qwen4-35b-a3b', 'chat', 'running', 2, 2, spec('Qwen/Qwen4-35B-A3B', 'sglang', 'v1.0.1', 2, ['--context-length=65536']), { services: ['qwen4', 'chat-default'], revision: 3, headroom: 12, priority: 10, maxInflight: 48, nearLimit: true, nearLimitReason: '排队请求持续大于 0 已超过 1 分钟；KV 缓存使用率 93%。' }),
    dep(2, 'glm-5.3-flash', 'chat', 'partial', 2, 1, spec('zai-org/GLM-5.3-Flash', 'vllm', 'v0.35.0', 4, ['--max-model-len=131072', '--enable-prefix-caching']), { revision: 2, fallbackFor: ['chat-default'] }),
    dep(3, 'qwen3.8-27b', 'chat', 'updating', 2, 2, { ...spec('Qwen/Qwen3.8-27B', 'vllm', 'v0.35.0', 1, ['--max-model-len=32768']), adapters: [{ name: 'finance', model: { source: 'huggingface', id: 'corp/qwen3.8-finance-lora' } }] }, { revision: 4, services: ['chat-default'], rollout: { from: 3, to: 4, updated: 1, total: 2 } }),
    dep(4, 'qwen3-asr-1.7b', 'asr', 'running', 2, 2, spec('Qwen/Qwen3-ASR-1.7B', 'vllm', 'v0.35.0', 1), {
      services: ['asr'], headroom: 64, warmStandby: 1, warmReady: 1,
      autoscale: { min: 1, max: 4, perReplica: 16, schedules: [{ cron: '0 8 * * 1-5', min: 2 }, { cron: '0 20 * * *', min: 1 }] },
      autoscaling: { min: 1, inflight: 13.4, queued: 0, needed: 2, perReplica: 11.2, basis: 'perReplica', nextAt: new Date(now + 9 * 3600_000).toISOString(), nextMin: 2 },
    }),
    dep(5, 'qwen3-tts-1.7b', 'tts', 'running', 1, 1, { ...spec('Qwen/Qwen3-TTS-1.7B', 'vllm-omni', 'v0.12.0', 1), resources: { layout: { tp: 1 }, memoryBudget: '12Gi' }, maxSessions: 20 }, { services: ['tts'] }),
    dep(6, 'qwen3-embedding-8b', 'embedding', 'updating', 1, 1, spec('Qwen/Qwen3-Embedding-8B', 'vllm', 'v0.34.0', 1), { services: ['embed'], revision: 2, rollout: { from: 1, to: 2, updated: 0, total: 1, blocked: '只有 1 个副本，且没有空闲的卡放新副本。要继续，需要先停旧副本再起新副本，期间服务中断约 3 分钟。' } }),
    dep(7, 'deepseek-r1', 'chat', 'waiting', 1, 0, spec('deepseek-ai/DeepSeek-R1', 'vllm', 'v0.35.0', 8), { services: [], coldStartSeconds: undefined, message: '没有节点同时空闲 8 张卡：gpu-01 空闲 2 张，gpu-02 空闲 4 张，gpu-03 空闲 4 张。' }),
    dep(8, 'private-model-v2', undefined, 'failed', 1, 0, { ...spec('/mnt/models/private-model-v2', 'custom', '1.2', 1), model: { source: 'local', id: '/mnt/models/private-model-v2' } }, { services: [], coldStartSeconds: undefined }),
    dep(1, 'flux.2-klein-4b', 'image', 'running', 1, 1, spec('black-forest-labs/FLUX.2-klein-4B', 'vllm-omni-image', 'v0.34.0', 1, ['--default-sampling-params={"0":{"num_inference_steps":4}}']), { services: ['image'] }),
  ]

  const replicas: Replica[] = []
  const place = (name: string, index: number, nodeIndex: number, cards: number[], state: Replica['state'], extra: Partial<Replica> = {}, member: Partial<Replica['members'][number]> = {}) => {
    const n = nodes[nodeIndex - 1]
    const d = deployments.find((x) => x.name === name)
    if (!n || !d) throw new Error(`假数据写错了：${name}`)
    const chosen = cards.map((c) => n.devices[c]).filter((x) => x !== undefined)
    const id = `${name}-r${index}`
    const holds = state !== 'failed' && state !== 'waiting'
    if (holds) {
      for (const card of chosen) Object.assign(card, { deployment: name, replica: id, memoryUsedBytes: card.memoryBytes * 0.87, utilization: 61 + card.index * 4, temperature: 58 + card.index, powerWatts: 480 + card.index * 9 })
    }
    replicas.push({
      id, deployment: name, index, revision: d.revision, state, inflight: state === 'running' ? 3 + index : 0, createdAt: at(86400), readyAt: state === 'running' ? at(86000) : undefined,
      placementReasons: ['节点已有模型缓存', '所选的卡之间是 NVLink'],
      members: [{
        rank: 0, node: n.name, devices: holds ? chosen.map((c) => c.uuid) : [], deviceIndexes: holds ? cards : [], phase: state === 'running' ? 'join' : undefined, progress: state === 'running' ? 1 : undefined, attempt: 1, port: 20030 + index,
        command: `docker run -d --name yaihub-${id} \\\n  --gpus '"device=${cards.join(',')}"' --network host \\\n  -v /var/lib/yaihub/models/huggingface/${d.spec.model.id}:/model:ro \\\n  ${d.spec.engine}:${d.spec.engineVersion} \\\n  --model=/model --port=${20030 + index} --api-key=<已隐藏>`,
        metrics: state === 'running' ? { running: 6 + index, waiting: name === 'qwen4-35b-a3b' ? 4 : 0, kvUsage: name === 'qwen4-35b-a3b' ? 0.93 : 0.41, preemptions: 0, memoryBytes: 21 * GiB, cpuPercent: 210 } : undefined,
        ...member,
      }],
      ...extra,
    })
  }
  place('qwen4-35b-a3b', 1, 1, [0, 1], 'running')
  place('qwen4-35b-a3b', 2, 2, [0, 1], 'running')
  place('glm-5.3-flash', 1, 1, [2, 3, 4, 5], 'running')
  const oom = 'ERROR 12-23 14:24:57 [core.py] torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 3.50 GiB. GPU 2 has a total capacity of 79.25 GiB of which 1.12 GiB is free.'
  place('glm-5.3-flash', 2, 3, [4, 5, 6, 7], 'failed', {
    diagnosis: {
      code: 'oom', title: '显存不足', phase: 'load', exitCode: 1, attempts: 4, at: at(420), matched: [oom],
      advice: '加载权重后，剩余显存放不下上下文所需的 KV 缓存。减小 --max-model-len，或增加每副本的卡数。',
      log: ['INFO 12-23 14:24:02 [api_server.py] vLLM API server version 0.35.0', 'INFO 12-23 14:24:41 [gpu_model_runner.py] Model loading took 52.84 GiB and 38.7 seconds', 'WARNING 12-23 14:24:55 [kv_cache_utils.py] Available KV cache memory is low', oom, 'ERROR 12-23 14:24:57 [core.py] EngineCore failed to start.'],
      suggestion: { label: '把上下文降到 65536 并重试', setArgs: ['--max-model-len=65536'] },
    },
  }, { phase: 'load', attempt: 4 })
  place('qwen3.8-27b', 1, 2, [2], 'draining', { revision: 3, inflight: 2, drainDeadline: new Date(now + 1500_000).toISOString() })
  place('qwen3.8-27b', 2, 5, [0], 'lost', { revision: 3, reason: '所在节点失联' })
  place('qwen3.8-27b', 3, 2, [3], 'running')
  place('qwen3.8-27b', 4, 3, [0], 'starting', {}, { phase: 'load', progress: 0.62, message: '正在加载第 9 个分片，共 14 个' })
  place('qwen3-asr-1.7b', 1, 4, [0], 'running')
  place('qwen3-asr-1.7b', 2, 3, [1], 'running', { sessions: 7 })
  place('qwen3-asr-1.7b', 3, 3, [3], 'running', { standby: true, inflight: 0 })
  place('qwen3-tts-1.7b', 1, 4, [1], 'running')
  place('flux.2-klein-4b', 1, 3, [7], 'running')
  place('qwen3-embedding-8b', 1, 4, [2], 'running', { revision: 1 })
  replicas.push({ id: 'deepseek-r1-r1', deployment: 'deepseek-r1', index: 1, revision: 1, state: 'waiting', reason: '没有节点同时空闲 8 张卡', members: [], createdAt: at(900) })
  place('private-model-v2', 1, 3, [2], 'failed', {
    diagnosis: { code: 'unknown', title: '未归类', advice: '没有匹配到已知的失败原因。请查看完整日志里最后一段报错。', phase: 'ready', exitCode: 137, attempts: 4, at: at(7200), log: ['loading /model', 'KeyError: \'rope_scaling\''] },
  }, { phase: 'ready', attempt: 4 })

  const image = (d: Deployment, revision: number) => `${{ vllm: 'vllm/vllm-openai', sglang: 'lmsysorg/sglang' }[d.spec.engine] ?? d.spec.engine}@sha256:${sha(d.spec.engine + revision, 12)}`
  const revisions = Object.fromEntries(deployments.map((d) => [d.name, Array.from({ length: d.revision }, (_, i): Revision => ({
    number: i + 1, image: image(d, i + 1), createdAt: at(86400 * (d.revision - i)), createdBy: i % 2 ? 'zhang' : 'admin',
    spec: i + 1 === d.revision ? d.spec : { ...d.spec, engineVersion: d.spec.engine === 'vllm' ? 'v0.34.0' : d.spec.engineVersion, args: ['--max-model-len=16384'] },
  }))]))

  const cache = (id: string, nodeIndex: number, use: CacheEntry['use'], extra: Partial<CacheEntry> = {}): CacheEntry => ({ modelId: id, node: `gpu-0${nodeIndex}`, state: 'complete', use, pinned: use === 'pinned', verifiedAt: at(86400 * 2), lastUsedAt: use === 'used' ? at(5) : at(86400 * 6), ...extra })
  const model = (id: string, name: string, size: number, caches: CacheEntry[], usedBy: string[], standbyReady: number, extra: Partial<ModelVersion> = {}): ModelVersion => {
    const shards = Math.max(1, Math.min(12, Math.round(size / 5)))
    return {
      id, name, source: 'huggingface', revision: sha(name, 40), sizeBytes: size * GB, usedBy, standbyWanted: usedBy.length ? 1 : 0, standbyReady, createdAt: at(86400 * 20),
      caches: caches.map((c) => ({ ...c, modelName: name, sizeBytes: size * GB })),
      files: [{ path: 'config.json', size: 6120 }, { path: 'tokenizer.json', size: 11_400_000 }, ...Array.from({ length: shards }, (_, i) => ({ path: `model-${String(i + 1).padStart(5, '0')}-of-${String(shards).padStart(5, '0')}.safetensors`, size: (size * GB) / shards }))].map((f) => ({ ...f, sha256: sha(name + f.path) })),
      ...extra,
    }
  }
  const models = [
    model('m1', 'Qwen/Qwen4-35B-A3B', 71, [cache('m1', 1, 'used'), cache('m1', 2, 'used'), cache('m1', 3, 'standby')], ['qwen4-35b-a3b'], 1),
    model('m2', 'zai-org/GLM-5.3-Flash', 212, [cache('m2', 1, 'used'), cache('m2', 3, 'used'), cache('m2', 2, 'standby', { state: 'downloading', doneBytes: 91 * GB, bytesPerSecond: 118e6 })], ['glm-5.3-flash'], 0),
    model('m3', 'Qwen/Qwen3.8-27B', 55, [cache('m3', 2, 'used'), cache('m3', 3, 'used'), cache('m3', 5, 'used')], ['qwen3.8-27b'], 1),
    model('m4', 'Qwen/Qwen3-ASR-1.7B', 4, [cache('m4', 3, 'used'), cache('m4', 4, 'used')], ['qwen3-asr-1.7b'], 0, { mirror: 'https://hf-mirror.com' }),
    model('m5', 'Qwen/Qwen3-TTS-1.7B', 4, [cache('m5', 4, 'used'), cache('m5', 1, 'pinned')], ['qwen3-tts-1.7b'], 1),
    model('m6', 'Qwen/Qwen3-Embedding-8B', 16, [cache('m6', 4, 'used'), cache('m6', 3, 'standby', { state: 'queued' })], ['qwen3-embedding-8b'], 0),
    model('m7', 'deepseek-ai/DeepSeek-R1', 688, [cache('m7', 2, 'idle', { state: 'failed', message: '磁盘空间不足：还差 214 GB。清理缓存后可以重新下载。' })], ['deepseek-r1'], 0),
    model('m8', 'corp/finance-llm', 30, [cache('m8', 1, 'idle'), cache('m8', 4, 'idle', { state: 'corrupted', message: 'model-00003-of-00006.safetensors 的 sha256 不一致' })], [], 0, { source: 'imported', revision: 'v3' }),
  ]
  for (const n of nodes) n.caches = models.flatMap((m) => m.caches.filter((c) => c.node === n.name))

  const engines: Engine[] = [
    { name: 'vllm', title: 'vLLM', description: '对话、向量、语音识别', versions: ['v0.35.0', 'v0.34.0'] },
    { name: 'sglang', title: 'SGLang', description: '对话、向量', versions: ['v1.0.1'] },
    { name: 'vllm-omni', title: 'vLLM-Omni', description: '语音合成、全模态', versions: ['v0.12.0'] },
    { name: 'vllm-omni-image', title: 'vLLM-Omni 图片生成', description: '按文字生成和编辑图片', versions: ['v0.34.0'] },
    { name: 'custom', title: '自定义', description: '你自己的镜像', versions: ['1.2'] },
  ]
  // 自定义引擎故意不写显存参数，用来看“无法限制显存”的提示。
  const budget: Record<string, Partial<EngineVersion['spec']>> = {
    vllm: { memory_budget_args: ['--gpu-memory-utilization={{memory_fraction}}'] },
    'vllm-omni': { memory_budget_args: ['--gpu-memory-utilization={{memory_fraction}}'] },
    sglang: { memory_budget_args: ['--mem-fraction-static={{memory_fraction_free}}'], memory_overhead: '2Gi' },
  }
  const versions: EngineVersion[] = engines.flatMap((e) => e.versions.map((v) => {
    const img = `${{ vllm: 'vllm/vllm-openai', sglang: 'lmsysorg/sglang', 'vllm-omni': 'vllm/vllm-omni', 'vllm-omni-image': 'vllm/vllm-omni' }[e.name] ?? 'registry.corp/private-server'}:${v}`
    return { engine: e.name, name: v, version: 1, builtin: e.name !== 'custom', yaml: e.name === 'vllm' ? vllmYaml(v) : yamlFor(e.name, v, img), spec: { engine: e.name, name: v, image: img, ...budget[e.name], ...PARAMS[e.name] }, createdAt: at(86400 * 30) }
  }))

  const level = (load: number, ttft: number, rate: number, meetsSlo: boolean, phase: BenchmarkLevel['phase']): BenchmarkLevel => ({
    load, phase, seconds: 60, requests: Math.round(rate * 60), errors: meetsSlo ? 0 : 3, requestRate: rate, outputTokenRate: rate * 256, tokenRate: rate * 1280, meetsSlo, sloShare: meetsSlo ? 0.99 : 0.71, peakKvUsage: Math.min(98, 8 + load), deviceUtilization: Math.min(99, 40 + load),
    ttft: { p50: ttft * 0.6, p90: ttft * 0.9, p95: ttft, p99: ttft * 1.3 }, tpot: { p50: 18, p90: 24, p95: 26, p99: 31 }, latency: { p50: 4800, p90: 6100, p95: 6400, p99: 7900 },
  })
  const bench = (id: string, days: number, extra: Partial<Benchmark> = {}): Benchmark => ({
    id, project: 'default', deployment: 'qwen4-35b-a3b', replicaTitle: '副本 #2', revision: 3, type: 'chat', mode: 'auto', state: 'succeeded', shape: '合成 1024 → 256', tool: 'GuideLLM 0.6.0', node: 'gpu-02', createdBy: 'zhang',
    createdAt: at(86400 * days), startedAt: at(86400 * days - 60), finishedAt: at(86400 * days - 960), slo: [{ metric: 'ttft', max: 1000 }, { metric: 'tpot', max: 50 }],
    levels: [level(1, 120, 0.7, true, 'ramp'), level(8, 210, 4.9, true, 'ramp'), level(32, 480, 15.2, true, 'ramp'), level(64, 930, 22.8, true, 'verify'), level(96, 2400, 24.1, false, 'refine')], safeLevel: 3,
    capacity: { concurrency: 64, requestRate: 22.8, outputTokenRate: 5837, tokenRate: 29184 }, bottleneck: { kind: 'memory', title: '显存（KV 缓存）', suggestion: 'KV 缓存先用满。增加每副本的卡数，或减小上下文长度。' }, profileId: `p-${id}`, command: 'guidellm benchmark --rate-type concurrent --rate 64 …', ...extra,
  })
  const service = (name: string, kind: string, targets: Service['spec']['targets'], rpm: number, state: Service['state'] = 'available', readyReplicas = 2, vision?: boolean, price?: Service['spec']['price'], fallback?: Service['spec']['fallback']): Service => ({ name, vision, project: ['asr', 'tts'].includes(kind) ? 'speech' : 'default', version: 2, spec: { targets, price, fallback }, state, readyReplicas, kind, balancing: '最少在途请求', requestsPerMinute: rpm, ttftP95: kind === 'chat' ? 312 : undefined, createdAt: at(86400 * 20) })
  const withRouting = (s: Service, routing: Service['spec']['routing'], cacheHitRate?: number): Service => ({ ...s, spec: { ...s.spec, routing }, cacheHitRate })
  return {
    users: [
      { name: 'admin', role: 'admin', password: 'yaihub123', createdAt: at(86400 * 40), lastLoginAt: at(300) },
      { name: 'zhang', role: 'operator', projects: ['default', 'speech'], password: 'yaihub123', createdAt: at(86400 * 20), lastLoginAt: at(7200) },
      { name: 'viewer', role: 'viewer', projects: ['default'], password: 'yaihub123', createdAt: at(86400 * 10), lastLoginAt: at(86400) },
      { name: 'newcomer', role: 'operator', projects: ['default'], password: 'yaihub123', mustChangePassword: true, createdAt: at(3600) },
      { name: 'wang', role: 'viewer', source: 'ldap', projects: ['speech'], password: 'yaihub123', disabled: true, createdAt: at(86400 * 35), lastLoginAt: at(86400 * 15) },
      { name: 'lin', role: 'user', source: 'ldap', projects: ['default', 'speech'], password: 'yaihub123', createdAt: at(86400 * 9), lastLoginAt: at(1800) },
      { name: 'mei', role: 'user', projects: ['default', 'speech'], adminProjects: ['speech'], password: 'yaihub123', createdAt: at(86400 * 12), lastLoginAt: at(5400) },
      { name: 'fresh', role: 'user', source: 'oidc', projects: [], password: 'yaihub123', createdAt: at(600), lastLoginAt: at(600) },
    ],
    accounts: [
      { name: 'release-pipeline', description: 'GitLab 发布流水线，找张工', role: 'operator', projects: ['default', 'speech'], createdAt: at(86400 * 85), tokens: [{ id: 'st1', createdAt: at(86400 * 85), expiresAt: at(-86400 * 5.5), lastUsedAt: at(1500) }, { id: 'st2', createdAt: at(3600), expiresAt: at(-86400 * 89.9) }] },
      { name: 'cost-report', role: 'viewer', allProjects: true, createdAt: at(86400 * 120), tokens: [{ id: 'st3', createdAt: at(86400 * 120), expiresAt: at(86400 * 3), lastUsedAt: at(86400 * 3) }] },
      { name: 'old-script', role: 'viewer', projects: ['speech'], disabled: true, createdAt: at(86400 * 200), tokens: [] },
    ],
    nodes, deployments, replicas, revisions, models, engines, versions,
    services: [
      withRouting(service('qwen4', 'chat', [{ deployment: 'qwen4-35b-a3b', weight: 100 }], 412, 'available', 2, true, { input: 2, cachedInput: 0.5, output: 8 }), 'prefix', 0.74),
      { ...service('chat-default', 'chat', [{ deployment: 'qwen4-35b-a3b', weight: 90 }, { deployment: 'qwen3.8-27b', weight: 10 }], 1260, 'available', 4, undefined, undefined, [{ deployment: 'glm-5.3-flash' }]), overloadedSince: at(330) },
      service('glm-5.3-flash', 'chat', [{ deployment: 'glm-5.3-flash', weight: 100 }], 88, 'partial', 1),
      service('asr', 'asr', [{ deployment: 'qwen3-asr-1.7b', weight: 100 }], 96),
      service('tts', 'tts', [{ deployment: 'qwen3-tts-1.7b', weight: 100 }], 41, 'available', 1),
      service('image', 'image', [{ deployment: 'flux.2-klein-4b', weight: 100 }], 6, 'available', 1, undefined, { image: 0.06 }),
      service('embed', 'embedding', [{ deployment: 'qwen3-embedding-8b', weight: 100 }], 730, 'available', 1),
      service('deepseek', 'chat', [{ deployment: 'deepseek-r1', weight: 100 }], 0, 'unavailable', 0, false),
      service('qwen4-max', 'chat', [{ external: 'dashscope', model: 'qwen4-max', weight: 100 }], 3, 'available', 0),
    ],
    keys: [
      { id: 'k1', name: '客服系统', project: 'default', prefix: 'yk_7e2b', version: 1, rpm: 6000, tpm: 2_000_000, maxSessions: 100, services: ['qwen4', 'asr', 'tts'], owner: 'zhang', maxInflight: 64, endUsers: 'plain', quota: { period: 'day', tokens: 50_000_000 }, quotaUsed: { tokens: 21_800_000, requests: 18432, images: 0, resetsAt: tomorrow }, createdAt: at(86400 * 30), lastUsedAt: at(3), requestsToday: 18432 },
      { id: 'k2', name: '知识库', project: 'default', prefix: 'yk_c41d', version: 1, services: [], owner: 'admin', maxInflight: 0, priority: 'low', createdAt: at(86400 * 25), lastUsedAt: at(40), requestsToday: 9210, expiresAt: new Date(now + 86400_000 * 90).toISOString() },
      { id: 'k3', name: '旧版脚本', project: 'default', prefix: 'yk_09af', version: 1, services: ['embed'], owner: 'wang', maxInflight: 4, createdAt: at(86400 * 60), lastUsedAt: at(86400 * 9), requestsToday: 0, expiresAt: at(86400 * 2) },
      { id: 'k5', name: '林的笔记本', project: 'default', person: 'lin', owner: 'lin', prefix: 'yk_31fa', version: 1, services: [], createdAt: at(86400 * 85), lastUsedAt: at(600), requestsToday: 42, quota: { period: 'day', requests: 200 }, quotaUsed: { tokens: 81_000, requests: 42, images: 0, resetsAt: tomorrow }, expiresAt: at(-86400 * 4.5) },
      { id: 'k6', name: '会议转写', project: 'speech', person: 'wang', owner: 'wang', prefix: 'yk_88d2', version: 1, services: ['asr'], createdAt: at(86400 * 40), lastUsedAt: at(86400 * 15), requestsToday: 0, expiresAt: at(-86400 * 50), paused: 'wang 的账号已停用。请找管理员' },
      { id: 'k4', name: '测试', project: 'speech', prefix: 'yk_b3e0', version: 2, revoked: true, services: [], createdAt: at(86400 * 50), requestsToday: 0 },
    ],
    secrets: [
      { name: 'hf-token', project: 'default', type: 'token', version: 2, createdAt: at(86400 * 30), updatedAt: at(86400 * 3) },
      { name: 'harbor', project: 'default', type: 'registry', version: 1, registry: 'harbor.corp', username: 'robot-yaihub', createdAt: at(86400 * 30) },
      { name: 'corp-ca', project: 'default', type: 'ca', version: 1, createdAt: at(86400 * 30) },
      { name: 'alert-hook', project: 'default', type: 'opaque', version: 1, createdAt: at(86400 * 12) },
      { name: 'dashscope-key', project: 'default', type: 'token', version: 1, createdAt: at(86400 * 12) },
      { name: 'claude-key', project: 'default', type: 'token', version: 1, createdAt: at(86400 * 2) },
      { name: 'backup-s3', project: 'default', type: 'opaque', version: 1, createdAt: at(86400 * 2) },
    ],
    settings: {
      version: 4, gatewayAddress: 'https://ai.corp:8000', migrateAfterSeconds: 120, maxParallelDownloads: 2, auditRetentionDays: 200, shapeRetentionDays: 7, catalogUrl: 'https://catalog.corp/engines', catalogPublicKey: 'MCowBQYDK2VwAyEA',
      env: { huggingface: { tokenSecret: 'hf-token' }, registrySecrets: ['harbor'], imageRewrites: [{ from: 'docker.io/vllm', to: 'harbor.corp/vllm' }], cacheHighWatermark: 85, cacheLowWatermark: 75, caSecret: 'corp-ca' },
      channels: [{ name: '值班群', type: 'wecom', urlSecret: 'alert-hook', minLevel: 'serious' }, { name: '工单', type: 'webhook', url: 'https://hooks.corp/yaihub', headerSecret: 'alert-hook', minLevel: 'warn' }],
      logSinks: [{ name: '公司日志', type: 'loki', address: 'https://loki.corp:3100', events: true, audit: true }],
      identity: { oidc: { enabled: true, title: '用公司账号登录', issuer: 'https://sso.corp/realms/main', clientId: 'yaihub' }, groupRules: [{ group: 'ai-ops', role: 'operator', projects: ['default', 'speech'] }], defaultRole: '' },
      backup: { at: '03:00', keep: 7, publicKey: 'age1qf0lkzvqxmq5sn7cxrdxm2tm6s2xfkwyv8x6zq2f3hh0x4d9n3qsyv8k0r', location: 's3://yaihub-backup/prod?endpoint=https%3A%2F%2Fminio.corp%3A9000', accessKey: 'yaihub', accessSecret: 'backup-s3' },
    },
    backup: { running: false, lastAt: at(3600 * 9 + 600), lastName: 'yaihub-1a88f4b0-20261228T190000Z.tar.gz.age', lastBytes: 48_300_000, lastSeconds: 6.4, nextAt: at(-3600 * 15) },
    gateways: [
      { id: 'gw-1', version: 'v0.9.0', online: true, addresses: ['10.0.8.21'] },
      { id: 'gw-2', version: 'v0.9.0', online: false, awaySince: at(86400 * 1.5), addresses: ['10.0.8.22'] },
      { id: 'gw-prod-1', version: 'v0.9.0', pool: 'prod', online: true, addresses: ['10.0.9.21'] },
    ],
    people: { 'default/zhang': { used: 9_120_000 }, 'default/lin': { used: 17_300_000 }, 'default/mei': { used: 41_000_000, quota: { period: 'month', tokens: 80_000_000 } } },
    projects: [
      { name: 'default', version: 1, selfService: true, description: '默认项目', deviceQuota: 0, pools: [], quota: { period: 'month', tokens: 500_000_000, images: 2000, cost: 1200 }, quotaUsed: { tokens: 212_400_000, requests: 81_204, images: 1720, cost: 486.3, resetsAt }, personQuota: { period: 'month', tokens: 20_000_000 }, createdAt: at(86400 * 40) },
      { name: 'speech', version: 3, selfService: true, description: '语音业务', deviceQuota: 5, pools: ['default', 'prod'], limits: { rpm: 6000, maxSessions: 200 }, createdAt: at(86400 * 20) },
    ],
    externals: [
      { name: 'dashscope', version: 2, spec: { baseUrl: 'https://dashscope.aliyuncs.com/compatible-mode/v1', secret: 'dashscope-key', format: 'openai', models: ['qwen4-max', 'qwen4-plus'], projects: ['default'], monthlyLimit: { tokens: 50_000_000 }, prices: { 'qwen4-max': { input: 6, cachedInput: 1.2, output: 24 } } }, state: 'available', used: { tokens: 12_400_000, requests: 5210, images: 0, cost: 96.4, resetsAt }, createdAt: at(86400 * 12) },
      { name: 'claude', version: 1, spec: { baseUrl: 'https://api.anthropic.com/v1', secret: 'claude-key', format: 'anthropic', models: ['claude-sonnet-5-6'], projects: [] }, state: 'available', used: { tokens: 0, requests: 0, images: 0, resetsAt }, createdAt: at(86400 * 2) },
    ],
    pools: [
      { name: 'default', version: 1, description: '没有指定资源池的节点' },
      { name: 'prod', version: 2, description: '生产', gatewayAddress: 'https://ai-prod.corp:8000', gateways: ['gw-prod-1'], settings: { httpsProxy: 'http://proxy-prod.corp:3128' } },
    ],
    directory: { checkedAt: at(3600 * 5), checked: 128, changed: 1, held: [] },
    presets: [],
    recipes: { enabled: true, source: 'https://recipes.vllm.ai', count: 158, updatedAt: at(5 * 3600), checkedAt: at(5 * 3600), changed: 2, refreshing: false },
    catalog: { enabled: true, released: at(86400 * 9), checkedAt: at(7 * 3600), changes: ['新增引擎版本 vllm v0.36.0，镜像 vllm/vllm-openai:v0.36.0', '模型配方：新增 Qwen4；修改 DeepSeek-V3.2'] },
    voices: [
      { name: 'xiaoming', project: 'speech', consent: '王小明，2026-12-01 签署授权书', text: '今天天气不错', description: '客服男声', services: ['tts'], contentType: 'audio/wav', sizeBytes: 412_000, uploadedBy: 'zhang', createdAt: at(86400 * 6), lastUsedAt: at(600), requests: 812, usage: [{ keyId: 'k1', keyName: '客服系统', requests: 812, lastUsedAt: at(600) }] },
    ],
    benchmarks: [
      bench('b2', 1, { input: { mode: 'auto', baseline: 'b1' }, comparison: [{ metric: 'tokenRate', title: '安全容量', unit: 'token/秒', before: 31400, after: 29184, change: -7.1, worse: true }], timeline: [{ name: 'kv_usage', unit: '%', labels: { replica: '副本 #2' }, points: Array.from({ length: 60 }, (_, i) => [Math.floor(now / 1000) - 86400 + i, 10 + i]) }] }),
      bench('b1', 9),
    ],
    tunings: [{
      id: 't1', project: 'default', deployment: 'qwen4-35b-a3b', revision: 3, state: 'succeeded', best: 2, message: '推荐“单批 token 数 16384”，吞吐比现在多 18%；有 1 组没有结果', warnings: [], slo: [{ metric: 'ttft', max: 1000 }, { metric: 'tpot', max: 50 }], estimatedMinutes: 36, createdBy: 'zhang',
      createdAt: at(86400 * 2), startedAt: at(86400 * 2), finishedAt: at(86400 * 2 - 1980),
      candidates: [
        { title: '现在的配置', values: {}, args: ['--max-num-seqs=64'], state: 'done', benchmark: 'b1', capacity: { concurrency: 64, requestRate: 22.8, outputTokenRate: 5837, tokenRate: 29184 }, ttftP95: 930, tpotP95: 26 },
        { title: '最大并发请求 256', values: { max_concurrency: '256' }, args: ['--max-num-seqs=256'], state: 'failed', message: '启动失败：显存不足。CUDA out of memory' },
        { title: '单批 token 数 16384', values: { batch_tokens: '16384' }, args: ['--max-num-seqs=64', '--max-num-batched-tokens=16384'], state: 'done', capacity: { concurrency: 80, requestRate: 26.9, outputTokenRate: 6886, tokenRate: 34437 }, ttftP95: 880, tpotP95: 31, gain: 18 },
      ],
    }],
    upgrades: [{
      id: 'u1', image: 'ghcr.io/yaibest/yaihub-node:0.2.0', state: 'waiting', createdBy: 'admin', createdAt: at(1800), updatedAt: at(1200),
      nodes: nodes.slice(0, 3).map((n, i) => ({ node: n.name, canary: i === 0, state: i === 0 ? ('done' as const) : ('pending' as const) })),
    }],
    audit: Array.from({ length: 46 }, (_, i): AuditLog => {
      const rows = [
        ['admin', 'deployment.update', 'deployment/qwen3.8-27b', 200, '引擎版本 v0.34.0 → v0.35.0'], ['zhang', 'service.update', 'service/chat-default', 200, '分流 100/0 → 90/10'],
        ['zhang', 'node.maintenance', 'node/gpu-06', 200, ''], ['viewer', 'deployment.delete', 'deployment/glm-5.3-flash', 403, '没有权限'], ['admin', 'secret.put', 'secret/hf-token', 200, '轮换'], ['admin', 'login', 'user/admin', 200, ''],
      ] as const
      const row = rows[i % rows.length] ?? rows[0]
      return { id: 1000 - i, time: at(600 + i * 4000), actor: row[0], action: row[1], object: row[2], status: row[3], detail: row[4], source: `10.0.8.${20 + (i % 5)}`, revision: row[1] === 'deployment.update' ? 4 : undefined }
    }),
    requests: Array.from({ length: 23 }, (_, i): RequestLog => {
      const rows: Omit<RequestLog, 'time' | 'id'>[] = [
        { key: 'k1', keyName: '客服系统', project: 'default', service: 'qwen4', endpoint: '/v1/chat/completions', gateway: 'gw-1', deployment: 'qwen4-35b-a3b', replica: 2, replicaId: 'r2', attempts: 1, status: 200, code: '', stage: 'wait', stages: { auth: 0.02, limit: 0.1, read: 3, route: 0.1, pick: 0.02, connect: 0.6, wait: 7840, generate: 5210 }, stream: true, ttftMs: 7843, latencyMs: 13_054, inputTokens: 48_120, outputTokens: 512 },
        { key: 'k2', keyName: '知识库', project: 'default', service: 'chat-default', endpoint: '/v1/chat/completions', gateway: 'gw-2', deployment: 'glm-5.3-flash', replica: 1, replicaId: 'r9', attempts: 2, status: 502, code: 'replica_unreachable', stage: 'connect', stages: { auth: 0.02, limit: 0.1, read: 2, route: 0.1, pick: 0.02, connect: 6012 }, stream: true, latencyMs: 6014 },
        { key: 'k2', keyName: '知识库', project: 'default', model: 'gpt-4o', endpoint: '/v1/chat/completions', gateway: 'gw-1', status: 404, code: 'model_not_found', stage: 'route', stages: { auth: 0.02, limit: 0.1, read: 1.2, route: 0.1 }, latencyMs: 1.5 },
        { key: 'playground/lin', keyName: '控制台体验', user: 'lin', project: 'default', service: 'qwen4', endpoint: '/v1/chat/completions', gateway: 'gw-1', status: 429, code: 'rate_limit_exceeded', stage: 'limit', stages: { auth: 0.02, read: 0.4, route: 0.1, limit: 0.1 }, latencyMs: 0.7 },
        { key: 'k2', keyName: '知识库', project: 'default', service: 'chat-default', endpoint: '/v1/chat/completions', gateway: 'gw-2', status: 503, code: 'overloaded', stage: 'queue', stages: { auth: 0.02, limit: 0.1, read: 2, route: 0.1, pick: 0.05, queue: 10_000 }, stream: true, latencyMs: 10_002 },
        { endpoint: '/v1/models', gateway: 'gw-1', status: 401, code: 'invalid_api_key', stage: 'auth', stages: { auth: 0.05 }, latencyMs: 0.1 },
      ]
      return { ...(rows[i % rows.length] as (typeof rows)[number]), time: at(20 + i * 900), id: i === 0 ? 'order-7' : `req-${(i * 7919 + 100_000).toString(36)}k2x9q4m7w3v8` }
    }),
    events: ([
      [52, 'serious', 'node/gpu-05', 'NodeLost', '节点失联，网关已停止转发'], [120, 'info', 'deployment/qwen3.8-27b', 'RolloutStarted', '开始滚动更新：修订 3 → 4'], [420, 'critical', 'deployment/glm-5.3-flash', 'ReplicaFailed', '副本 #2 失败：显存不足'],
      [900, 'warn', 'deployment/deepseek-r1', 'Waiting', '等待资源：没有节点同时空闲 8 张卡'], [1500, 'good', 'deployment/qwen4-35b-a3b', 'ReplicaReady', '副本 #2 运行中'], [2600, 'info', 'deployment/qwen3-asr-1.7b', 'AutoScaled', '正在处理 21 个，每个副本 11.2 个，由 1 个加到 2 个'], [3400, 'info', 'service/chat-default', 'ServiceUpdated', '分流 100/0 → 90/10'], [5200, 'info', 'deployment/qwen3-asr-1.7b', 'AutoScaled', '最近 15 分钟最多正在处理 7 个，每个副本 11.2 个，由 2 个减到 1 个'], [7200, 'critical', 'node/gpu-06', 'DeviceFaulty', '卡 2 故障：Xid 79'],
    ] as const).map(([ago, level, object, reason, message], i) => ({ id: 500 - i, time: at(ago), level, object, reason, message, actor: reason === 'ServiceUpdated' ? 'zhang' : undefined })),
  }
}
