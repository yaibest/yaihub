// SPDX-License-Identifier: Apache-2.0
// 调用示例代码。
import { api } from '../api/client.ts'
import { useQuery } from '../api/query.ts'

/** 网关地址取全局设置；没设置或没有权限读取时，按默认端口猜一个。 */
export function useGatewayUrl(): string {
  const { data } = useQuery('settings', () => api('get', '/settings'), 0)
  const address = data?.gatewayAddress?.replace(/\/+$/, '').replace(/\/v1$/, '')
  if (!address) return `http://${location.hostname}:8000`
  return /^https?:\/\//.test(address) ? address : `http://${address}`
}

/** 把示例里的占位换成真的密钥。只用在刚建好密钥的那一刻：明文不会再出现第二次。 */
export const withKey = (code: string, key: string): string => code.replace(/\$?YAIHUB_KEY/g, () => key)

/** image 表示示例里带一张图片：对话是看图，图片生成是改图。 */
export type SnippetInput = { text?: string; voice?: string; format?: string; image?: boolean; size?: string; count?: number; steps?: number }
const ASK = '图里有什么？'
const DRAW = '雪地里的一只红狐狸'
const REDRAW = '把背景换成海边'
const quote = (text: string) => text.replace(/'/g, `'\\''`)
const shell = (value: unknown) => quote(JSON.stringify(value))

export function curlFor(gateway: string, service: string, kind: string | undefined, input: SnippetInput = {}): string {
  const head = (path: string) => `curl ${gateway}/v1/${path} \\\n  -H "Authorization: Bearer $YAIHUB_KEY"`
  const json = (path: string, body: object, tail = '') =>
    `${head(path)} \\\n  -H "Content-Type: application/json" \\\n  -d '${shell(body)}'${tail}`
  switch (kind) {
    case 'asr':
      return `${head('audio/transcriptions')} \\\n  -F model=${service} -F file=@meeting.wav`
    case 'tts':
      return json(
        'audio/speech',
        { model: service, input: input.text ?? '您好，请问有什么可以帮您？', voice: input.voice || 'default', response_format: input.format ?? 'wav' },
        ` \\\n  -o hello.${input.format ?? 'wav'}`,
      )
    case 'image': {
      const { size, count = 1, steps } = input
      const save = ` \\\n  | jq -r '.data[0].b64_json' | base64 -d > image.png`
      if (!input.image) return json('images/generations', { model: service, prompt: input.text || DRAW, size: size ?? '1024x1024', n: count, num_inference_steps: steps }, save)
      const more = [size && `size=${size}`, count > 1 && `n=${count}`, steps && `num_inference_steps=${steps}`].filter(Boolean).map((f) => ` -F ${f}`).join('')
      return `${head('images/edits')} \\\n  -F model=${service} -F image=@photo.jpg${more} \\\n  --form-string 'prompt=${quote(input.text || REDRAW)}'${save}`
    }
    case 'embedding':
      return json('embeddings', { model: service, input: ['退货流程是什么'] })
    case 'rerank':
      return json('rerank', { model: service, query: '退货流程', documents: ['七天内可以退货', '营业时间为九点到六点'] })
    default:
      if (input.image) {
        // 图片转成 base64 后很长，放不进命令行参数，所以从标准输入传
        const body = JSON.stringify({ model: service, messages: [{ role: 'user', content: [{ type: 'image_url', image_url: { url: 'data:image/jpeg;base64,@IMAGE@' } }, { type: 'text', text: input.text || ASK }] }], stream: true })
        return `${head('chat/completions')} \\\n  -H "Content-Type: application/json" \\\n  -d @- <<EOF\n${body.replace(/[\\$`]/g, '\\$&').replace('@IMAGE@', () => "$(base64 < photo.jpg | tr -d '\\n')")}\nEOF`
      }
      return json('chat/completions', { model: service, messages: [{ role: 'user', content: input.text ?? '你好' }], stream: true })
  }
}

export function pythonFor(gateway: string, service: string, kind: string | undefined, input: SnippetInput = {}): string {
  const s = JSON.stringify
  const head = `from openai import OpenAI\n\nclient = OpenAI(base_url=${s(`${gateway}/v1`)}, api_key="YAIHUB_KEY")\n`
  switch (kind) {
    case 'asr':
      return `${head}result = client.audio.transcriptions.create(\n    model=${s(service)}, file=open("meeting.wav", "rb")\n)\nprint(result.text)`
    case 'tts':
      return `${head}audio = client.audio.speech.create(\n    model=${s(service)}, voice=${s(input.voice || 'default')},\n    input=${s(input.text ?? '您好，请问有什么可以帮您？')}, response_format=${s(input.format ?? 'wav')},\n)\naudio.write_to_file("hello.${input.format ?? 'wav'}")`
    case 'image': {
      const { size, count = 1, steps } = input
      const args = [`model=${s(service)}`, input.image && 'image=open("photo.jpg", "rb")', `prompt=${s(input.text || (input.image ? REDRAW : DRAW))}`, (size || !input.image) && `size=${s(size ?? '1024x1024')}`, count > 1 && `n=${count}`, steps && `extra_body={"num_inference_steps": ${steps}}`].filter(Boolean)
      return `import base64\n\n${head}result = client.images.${input.image ? 'edit' : 'generate'}(\n${args.map((a) => `    ${a},\n`).join('')})\nfor i, image in enumerate(result.data):\n    open(f"image-{i}.png", "wb").write(base64.b64decode(image.b64_json))`
    }
    case 'embedding':
      return `${head}result = client.embeddings.create(model=${s(service)}, input=["退货流程是什么"])\nprint(result.data[0].embedding)`
    case 'rerank':
      return `import requests\n\nresult = requests.post(\n    ${s(`${gateway}/v1/rerank`)},\n    headers={"Authorization": "Bearer YAIHUB_KEY"},\n    json={"model": ${s(service)}, "query": "退货流程", "documents": ["七天内可以退货"]},\n    timeout=30,\n)\nprint(result.json())`
    default:
      if (input.image) {
        return `import base64\n\n${head}image = base64.b64encode(open("photo.jpg", "rb").read()).decode()\nstream = client.chat.completions.create(\n    model=${s(service)}, stream=True,\n    messages=[{"role": "user", "content": [\n        {"type": "image_url", "image_url": {"url": f"data:image/jpeg;base64,{image}"}},\n        {"type": "text", "text": ${s(input.text || ASK)}},\n    ]}],\n)\nfor chunk in stream:\n    if chunk.choices:\n        print(chunk.choices[0].delta.content or "", end="")`
      }
      return `${head}stream = client.chat.completions.create(\n    model=${s(service)}, messages=[{"role": "user", "content": ${s(input.text ?? '你好')}}], stream=True\n)\nfor chunk in stream:\n    if chunk.choices:\n        print(chunk.choices[0].delta.content or "", end="")`
  }
}
