// SPDX-License-Identifier: Apache-2.0
// 体验页的推理调用：经控制面转给网关，请求和响应与 OpenAI 接口一致。
import { externalOf } from '../lib/targets.ts'
import { API_PREFIX, send } from './client.ts'
import { readSse } from './sse.ts'

export interface HandledBy {
  replica?: string
  deployment?: string
}
export interface ChatMessage {
  role: 'user' | 'assistant'
  content: string
  /** data: 开头的图片。 */
  images?: readonly string[]
}
export interface ChatStats extends HandledBy {
  firstTokenMs?: number
  totalMs: number
  tokens?: number
}

const url = (path: string) => `${API_PREFIX}/playground/${path}`
/** 网关用“部署名/序号”说明由哪个副本处理；外部来源没有副本，只有名字。 */
const handledBy = (res: Response): HandledBy => {
  const by = res.headers.get('X-Yaihub-Replica') ?? ''
  if (externalOf(by) !== undefined) return { deployment: by }
  const [deployment, replica] = by.split('/')
  return { deployment: deployment || undefined, replica: replica && `#${replica}` }
}

interface ChatChunk {
  choices?: { delta?: { content?: string | null; reasoning_content?: string | null } }[]
  usage?: { completion_tokens?: number } | null
  error?: { message?: string }
}

/** 有图片时，内容写成 OpenAI 的分段格式。 */
const toWire = ({ role, content, images }: ChatMessage) => ({
  role,
  content: images?.length ? [...images.map((url) => ({ type: 'image_url', image_url: { url } })), ...(content ? [{ type: 'text', text: content }] : [])] : content,
})

export async function chat(model: string, messages: ChatMessage[], onText: (text: string) => void, signal: AbortSignal): Promise<ChatStats> {
  const start = performance.now()
  const res = await send(url('v1/chat/completions'), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ model, messages: messages.map(toWire), stream: true, stream_options: { include_usage: true } }),
    signal,
  })
  let firstTokenMs: number | undefined
  let tokens: number | undefined
  let failure: string | undefined
  await readSse(res, ({ data }) => {
    if (data === '[DONE]') return
    const chunk = JSON.parse(data) as ChatChunk
    if (chunk.error) failure = chunk.error.message ?? '引擎返回了错误'
    const delta = chunk.choices?.[0]?.delta
    const text = delta?.content ?? ''
    if ((text || delta?.reasoning_content) && firstTokenMs === undefined) firstTokenMs = performance.now() - start
    if (text) onText(text)
    tokens = chunk.usage?.completion_tokens ?? tokens
  })
  if (failure) throw new Error(failure)
  return { ...handledBy(res), firstTokenMs, tokens, totalMs: performance.now() - start }
}

export async function transcribe(model: string, file: File, signal: AbortSignal): Promise<{ text: string; ms: number } & HandledBy> {
  const start = performance.now()
  const form = new FormData()
  form.append('model', model)
  form.append('file', file)
  const res = await send(url('v1/audio/transcriptions'), { method: 'POST', body: form, signal })
  const { text } = (await res.json()) as { text: string }
  return { text, ms: performance.now() - start, ...handledBy(res) }
}

export async function speak(model: string, input: string, voice: string, format: string, signal: AbortSignal): Promise<{ audio: Blob; ms: number } & HandledBy> {
  const start = performance.now()
  const res = await send(url('v1/audio/speech'), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ model, input, voice, response_format: format }),
    signal,
  })
  return { audio: await res.blob(), ms: performance.now() - start, ...handledBy(res) }
}

export interface DrawInput {
  text: string
  /** 不填时，文生图用引擎的默认尺寸，改图跟着参考图。 */
  size?: string
  count: number
  steps?: number
  /** 参考图，data: 开头。有的话走编辑接口。 */
  images: readonly string[]
}
export interface DrawnImages extends HandledBy {
  /** data: 开头的图片。 */
  images: string[]
  format: string
  size?: string
  ms: number
}

function asBlob(url: string): Blob {
  const [head = '', data = ''] = url.split(',', 2)
  return new Blob([Uint8Array.from(atob(data), (c) => c.charCodeAt(0))], { type: /^data:([^;]+)/.exec(head)?.[1] })
}

export async function drawImages(model: string, { text, size, count, steps, images }: DrawInput, signal: AbortSignal): Promise<DrawnImages> {
  const start = performance.now()
  const fields = { model, prompt: text, ...(size && { size }), n: count, ...(steps && { num_inference_steps: steps }), response_format: 'b64_json' }
  let init: RequestInit = { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(fields) }
  if (images.length) {
    const form = new FormData()
    for (const [key, value] of Object.entries(fields)) form.append(key, String(value))
    images.forEach((url, i) => {
      const blob = asBlob(url)
      form.append(images.length > 1 ? 'image[]' : 'image', blob, `${i + 1}.${blob.type.split('/')[1]}`)
    })
    init = { body: form }
  }
  const res = await send(url(`v1/images/${images.length ? 'edits' : 'generations'}`), { method: 'POST', ...init, signal })
  const out = (await res.json()) as { data: { b64_json: string }[]; output_format?: string; size?: string }
  const format = out.output_format ?? 'png'
  return { images: out.data.map((d) => `data:image/${format};base64,${d.b64_json}`), format, size: out.size, ms: performance.now() - start, ...handledBy(res) }
}
