// SPDX-License-Identifier: Apache-2.0
// 假的模型广场、预设和推荐配置。参数和预设直接读内置的 catalog，不另写一份。
import { readFileSync } from 'node:fs'
import { parse } from 'yaml'
import type { EngineVersion, HubFit, HubModel, LaunchChange, ModelRef, Preset, Recommendation, RecommendInput, RecommendOption } from '../src/api/types.ts'

const catalog = (path: string): unknown => parse(readFileSync(`../../catalog/${path}`, 'utf8'))
export const PRESETS = (catalog('presets/default.yaml') as { presets: Preset[] }).presets
const spec = (file: string) => {
  const { params, aliases } = catalog(`engines/${file}.yaml`) as EngineVersion['spec']
  return { params, aliases }
}
export const PARAMS: Record<string, Partial<EngineVersion['spec']>> = { vllm: spec('vllm-v0.35.0'), sglang: spec('sglang-v1.0.1'), 'vllm-omni-image': spec('vllm-omni-image-v0.34.0') }

const GB = 1e9
const fit = (size: number): HubFit =>
  size < 70 * GB ? { state: 'card', text: '一张卡放得下' } : size < 140 * GB ? { state: 'cards', text: '要 2 张空闲的卡' } : { state: 'none', text: `放不下：约需 ${Math.round(size / 2 ** 30 + 2)} GiB，单张卡最多剩 78.8 GiB` }
const HUB = ([
  ['Qwen/Qwen3-8B', 'chat', 16.4, 8.2, '通义千问3-8B', 'Qwen3'],
  ['Qwen/Qwen3-0.6B', 'chat', 1.5, 0.6, '通义千问3-0.6B', 'Qwen3'],
  ['Qwen/Qwen3-235B-A22B', 'chat', 470, 235, '通义千问3-235B-A22B', 'Qwen3'],
  ['Qwen/Qwen3-VL-8B-Instruct', 'chat', 17.5, 8.8, '通义千问3-VL-8B', 'Qwen3'],
  ['Qwen/Qwen3-32B', 'chat', 65.5, 32.8, '通义千问3-32B', 'Qwen3'],
  ['Qwen/Qwen3-Next-80B', 'chat', 120, 80, undefined, undefined],
  ['Qwen/Qwen3-Embedding-0.6B', 'embedding', 1.2, 0.6, undefined, undefined],
  ['meta-llama/Llama-4-8B-Instruct', 'chat', 16, 8, undefined, 'Llama 4'],
  ['black-forest-labs/FLUX.2-klein-4B', 'image', 16, 8, undefined, 'FLUX.2-klein'],
  ['Comfy-Org/flux-single-file', 'image', 24, 12, undefined, undefined],
] as const).map(([id, type, size, params, title, recipe], i): Omit<HubModel, 'source'> => ({
  id, type, vision: id.includes('-VL-') || undefined, title, recipe, sizeBytes: size * GB, params: params * GB, downloads: 900_000 - i * 70_000, license: 'apache-2.0', gated: id.startsWith('meta'), safetensors: true, updatedAt: '2026-11-20T00:00:00Z', fit: fit(size * GB),
  notice: id.startsWith('Comfy') ? '多半是给 ComfyUI 等工具用的单个文件，或只是 LoRA，可能不能直接部署' : undefined,
}))

export function searchHub(q: URLSearchParams) {
  const words = (q.get('q') ?? '').toLowerCase().split(/\s+/)
  const items = HUB.filter((m) => words.every((w) => m.id.toLowerCase().includes(w)) && (!q.get('type') || m.type === q.get('type')) && m.id.toLowerCase().startsWith((q.get('owner') ?? '').toLowerCase()))
  const source = q.get('source') === 'huggingface' ? 'huggingface' : 'modelscope'
  return { items: items.map((m) => ({ ...m, source })), total: source === 'modelscope' ? items.length : -1, more: false }
}

const freeName = (id: string, taken: readonly string[]) => {
  const want = (id.split('/').pop() ?? 'model').toLowerCase()
  let name = want
  for (let i = 2; taken.includes(name); i++) name = `${want}-${i}`
  return name
}

/** 图片模型只有一档：独占一张卡。 */
const recommendImage = (input: RecommendInput, ref: ModelRef, name: string, sizeBytes: number): Recommendation => ({
  ref,
  model: { type: 'image', architecture: 'Flux2KleinPipeline', sizeBytes, warnings: [] }, engine: 'vllm-omni-image', engineVersion: 'v0.34.0', preset: 'general', alternatives: [],
  notes: ['FLUX.2-klein：这个模型 4 步就够，已设为默认；请求里可以用 num_inference_steps 改'],
  options: [{
    tier: 'balanced', title: '均衡', reasons: ['独占一张空闲的卡，不受别的副本影响'], memoryBytes: sizeBytes + 5 * 2 ** 30, placement: { node: 'gpu-03', devices: [1] },
    input: { name, project: input.project, replicas: 1, spec: { model: ref, engine: 'vllm-omni-image', engineVersion: 'v0.34.0', args: ['--default-sampling-params={"0":{"num_inference_steps":4}}'], resources: { layout: { tp: 1 } } } },
  }],
})

const OFFICIAL = 'vllm serve Qwen/Qwen3-32B \\\n  --tensor-parallel-size 2 \\\n  --reasoning-parser qwen3 \\\n  --enable-auto-tool-choice \\\n  --tool-call-parser hermes'
const officialChanges = (context: number, tools: boolean): LaunchChange[] => [
  { name: '--reasoning-parser', from: 'qwen3', to: 'qwen3', kind: 'kept', reason: '官方写的' },
  ...(tools ? [{ name: '--tool-call-parser', from: 'hermes', to: 'hermes', kind: 'kept', reason: '官方写的' } as const] : []),
  { name: '--tensor-parallel-size', from: '2', to: '1', kind: 'recomputed', reason: '一张卡放得下' },
  { name: '--max-model-len', to: String(context), kind: 'added', reason: '按用途加的' },
]

/** 官方配方、粘贴的命令：启动方式从哪来，和原来有什么不同。 */
function launchOf(input: RecommendInput, id: string): Partial<Recommendation> {
  if (input.command) {
    return {
      launch: { kind: 'command', title: '粘贴的命令', command: input.command }, service: /--served-model-name[ =](\S+)/.exec(input.command)?.[1],
      notes: input.command.includes('HF_TOKEN') ? ['HF_TOKEN 是密钥，没有带过来。请先存成凭据再引用'] : [],
      trust: input.command.includes('--chat-template') ? ['--chat-template 会加载仓库里的文件'] : [],
      confirm: input.command.includes('--disable-log') ? ['命令关掉了日志，出问题时看不到原因'] : [],
    }
  }
  if (id === 'Qwen/Qwen3-32B') {
    const used = input.useImage ?? false
    return {
      launch: { kind: 'official', title: 'vLLM 官方配方', url: 'https://recipes.vllm.ai/Qwen/Qwen3-32B', updated: '2026-12-23', command: OFFICIAL },
      image: { state: 'old', image: 'vllm/vllm-openai:v0.36.0', used, need: 'vLLM ≥ 0.36.0', have: '0.35.0', text: used ? '用官方的镜像 vllm/vllm-openai:v0.36.0，其余配置沿用引擎版本 v0.35.0' : '官方要求 vLLM ≥ 0.36.0，登记的最新是 0.35.0，可能起不来' },
      features: [
        { name: 'tool_calling', title: '工具调用', description: '', on: input.features?.tool_calling ?? true, default: true },
        { name: 'spec_decoding', title: '投机解码', description: '用一个小模型先猜，再由大模型核对', on: false, default: false, problem: '要另外下载草稿模型，现在的卡放不下' },
      ],
    }
  }
  if (id === 'Qwen/Qwen3-Next-80B') return { launch: { kind: 'none', title: '没有找到官方的启动方式，用引擎的默认参数' }, commands: [{ command: 'vllm serve Qwen/Qwen3-Next-80B --port 8000 --tensor-parallel-size 4 --max-model-len 262144', engine: 'vllm' }] }
  return { launch: { kind: 'none', title: '没有找到官方的启动方式，用引擎的默认参数' } }
}

export function recommend(input: RecommendInput, taken: readonly string[], presets: readonly Preset[] = PRESETS): Recommendation {
  const id = input.model?.id || (/vllm serve ([\w.-]+\/[\w.-]+)/.exec(input.command ?? '')?.[1] ?? '')
  const ref: ModelRef = { ...(input.model ?? { source: 'huggingface' }), id }
  const size = (HUB.find((m) => m.id === id)?.sizeBytes ?? 4 * GB)
  if (HUB.find((m) => m.id === id)?.type === 'image') return recommendImage(input, ref, freeName(id, taken), size)
  const preset = presets.find((p) => p.name === input.preset) ?? PRESETS[0]
  const target = Number(preset?.values.context_length ?? 32768)
  const model = { type: 'chat' as const, architecture: 'Qwen3ForCausalLM', vision: id.includes('-VL-'), sizeBytes: size, contextLength: 131072, ...(id.includes('MiniCPM') ? { remoteCode: true, warnings: ['这个仓库带有自己的代码。引擎没有内置支持它时，要打开“远程代码”才能启动；只对信任的来源打开'] } : { warnings: [] }) }
  const base = { ref, model, engine: 'vllm', engineVersion: 'v0.35.0', preset: preset?.name ?? 'general', notes: [], ...launchOf(input, id) }
  if (/private/.test(id)) return { ...base, model: { warnings: ['读不到 config.json'] }, options: [], problem: '读不到模型大小，算不出推荐配置。可以自定义部署，由引擎判断能不能运行', alternatives: [] }
  if (fit(size).state === 'none') {
    const alternatives = HUB.filter((m) => m.id.startsWith(id.split('-', 1)[0] ?? '') && m.type === 'chat' && (m.sizeBytes ?? 0) < 70 * GB).map((m) => ({ ...m, source: ref.source }))
    const siblings: Recommendation['siblings'] = [
      { id: `${id}-FP8`, title: 'FP8', precision: 'fp8', memoryBytes: 250 * GB, fit: fit(250 * GB) },
      { id: `${id}-AWQ`, title: 'AWQ', precision: 'int4', memoryBytes: 132 * GB, fit: fit(132 * GB), recommended: true },
    ]
    return { ...base, options: [], problem: fit(size).text, alternatives, siblings }
  }
  const name = freeName(id, taken)
  const official = base.launch?.kind === 'official' || base.launch?.kind === 'command'
  const tools = base.features?.find((f) => f.name === 'tool_calling')?.on ?? false
  const { replicas = 1, devices = 1, nodes } = input
  const members = nodes ? ['gpu-03', 'gpu-04', 'gpu-05'].slice(0, nodes).map((node, rank) => ({ rank, node, devices: Array.from({ length: devices / nodes }, (_, i) => i) })) : undefined
  const option = (tier: RecommendOption['tier'], title: string, context: number, budget: number | undefined, concurrency: number, reason: string): RecommendOption => ({
    tier, title, contextLength: context, concurrency, reasons: [reason], memoryBytes: (budget ?? 72) * 2 ** 30, placement: { node: 'gpu-03', devices: members?.[0]?.devices ?? Array.from({ length: devices }, (_, i) => i + 1), members },
    changes: official ? officialChanges(context, tools) : undefined,
    input: { name, project: input.project, replicas, spec: { model: ref, engine: 'vllm', engineVersion: 'v0.35.0', ...(base.image?.used ? { image: base.image.image } : {}), args: [...(official ? ['--reasoning-parser=qwen3'] : []), ...(tools ? ['--enable-auto-tool-choice', '--tool-call-parser=hermes'] : []), `--max-model-len=${context}`], resources: { layout: { tp: devices, nodes }, ...(budget ? { memoryBudget: `${budget}Gi` } : {}) } } },
  })
  const weights = Math.ceil(size / 2 ** 30)
  return {
    ...base, alternatives: [],
    options: [
      ...(official ? [option('official', base.launch?.kind === 'command' ? '按命令' : '官方', 40960, undefined, 6, '参数照官方写的，只把卡数换成现在的卡')] : []),
      ...(devices === 1 ? [
        option('lean', '省资源', 8192, weights + 3, 1.2, '占用最少，能跑起来，适合试用'),
        option('balanced', '均衡', target, weights + 20, 4, `满足“${preset?.title}”：${preset?.description}`),
      ] : []),
      option('performance', '高并发', target, undefined, 12.5, '独占一张空闲的卡，不受别的副本影响'),
    ],
  }
}
