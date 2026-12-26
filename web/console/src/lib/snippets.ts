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

/** image 表示示例里带一张图片。 */
export type SnippetInput = { text?: string; voice?: string; format?: string; image?: boolean }
const ASK = '图里有什么？'
const shell = (value: unknown) => JSON.stringify(value).replace(/'/g, `'\\''`)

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
