// SPDX-License-Identifier: Apache-2.0
// 体验页的推理调用：经控制面转给网关，请求和响应与 OpenAI 接口一致。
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
/** 网关用“部署名/序号”说明由哪个副本处理。 */
const handledBy = (res: Response): HandledBy => {
  const [deployment, replica] = res.headers.get('X-Yaihub-Replica')?.split('/') ?? []
  return { deployment, replica: replica && `#${replica}` }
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
