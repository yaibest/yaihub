// SPDX-License-Identifier: Apache-2.0
// 假的模型广场、预设和推荐配置。参数和预设直接读内置的 catalog，不另写一份。
import { readFileSync } from 'node:fs'
import { parse } from 'yaml'
import type { EngineVersion, HubFit, HubModel, Preset, Recommendation, RecommendInput, RecommendOption } from '../src/api/types.ts'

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
const recommendImage = (input: RecommendInput, name: string, sizeBytes: number): Recommendation => ({
  model: { type: 'image', architecture: 'Flux2KleinPipeline', sizeBytes, warnings: [] }, engine: 'vllm-omni-image', engineVersion: 'v0.34.0', preset: 'general', alternatives: [],
  notes: ['FLUX.2-klein：这个模型 4 步就够，已设为默认；请求里可以用 num_inference_steps 改'],
  options: [{
    tier: 'balanced', title: '均衡', reasons: ['独占一张空闲的卡，不受别的副本影响'], memoryBytes: sizeBytes + 5 * 2 ** 30, placement: { node: 'gpu-03', devices: [1] },
    input: { name, project: input.project, replicas: 1, spec: { model: input.model, engine: 'vllm-omni-image', engineVersion: 'v0.34.0', args: ['--default-sampling-params={"0":{"num_inference_steps":4}}'], resources: { layout: { tp: 1 } } } },
  }],
})

export function recommend(input: RecommendInput, taken: readonly string[], presets: readonly Preset[] = PRESETS): Recommendation {
  const id = input.model.id
  const size = (HUB.find((m) => m.id === id)?.sizeBytes ?? 4 * GB)
  if (HUB.find((m) => m.id === id)?.type === 'image') return recommendImage(input, freeName(id, taken), size)
  const preset = presets.find((p) => p.name === input.preset) ?? PRESETS[0]
  const target = Number(preset?.values.context_length ?? 32768)
  const model = { type: 'chat' as const, architecture: 'Qwen3ForCausalLM', vision: id.includes('-VL-'), sizeBytes: size, contextLength: 131072, ...(id.includes('MiniCPM') ? { remoteCode: true, warnings: ['这个仓库带有自己的代码。引擎没有内置支持它时，要打开“远程代码”才能启动；只对信任的来源打开'] } : { warnings: [] }) }
  const base = { model, engine: 'vllm', engineVersion: 'v0.35.0', preset: preset?.name ?? 'general', notes: [] }
  if (/private/.test(id)) return { ...base, model: { warnings: ['读不到 config.json'] }, options: [], problem: '读不到模型大小，算不出推荐配置。可以自定义部署，由引擎判断能不能运行', alternatives: [] }
  if (fit(size).state === 'none') {
    const alternatives = HUB.filter((m) => m.id.startsWith(id.split('-', 1)[0] ?? '') && m.type === 'chat' && (m.sizeBytes ?? 0) < 70 * GB).map((m) => ({ ...m, source: input.model.source }))
    return { ...base, options: [], problem: fit(size).text, alternatives }
  }
  const name = freeName(id, taken)
  const option = (tier: RecommendOption['tier'], title: string, context: number, budget: number | undefined, concurrency: number, reason: string): RecommendOption => ({
    tier, title, contextLength: context, concurrency, reasons: [reason], memoryBytes: (budget ?? 72) * 2 ** 30, placement: { node: 'gpu-03', devices: [1] },
    input: { name, project: input.project, replicas: 1, spec: { model: input.model, engine: 'vllm', engineVersion: 'v0.35.0', args: [`--max-model-len=${context}`], resources: { layout: { tp: 1 }, ...(budget ? { memoryBudget: `${budget}Gi` } : {}) } } },
  })
  const weights = Math.ceil(size / 2 ** 30)
  return {
    ...base, alternatives: [],
    options: [
      option('lean', '省资源', 8192, weights + 3, 1.2, '占用最少，能跑起来，适合试用'),
      option('balanced', '均衡', target, weights + 20, 4, `满足“${preset?.title}”：${preset?.description}`),
      option('performance', '高并发', target, undefined, 12.5, '独占一张空闲的卡，不受别的副本影响'),
    ],
  }
}
