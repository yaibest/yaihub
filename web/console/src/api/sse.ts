// SPDX-License-Identifier: Apache-2.0
// 用 fetch 读取 SSE：EventSource 不能带 Authorization 头。

export interface SseMessage {
  event: string
  data: string
  id?: string
}

/** 增量解析 SSE 文本；网络分块可以落在任意位置，包括 CRLF 中间。 */
export class SseParser {
  private buffer = ''
  private event = ''
  private data: string[] = []
  private id: string | undefined

  push(chunk: string): SseMessage[] {
    this.buffer += chunk
    const out: SseMessage[] = []
    for (;;) {
      const at = this.buffer.search(/[\r\n]/)
      if (at < 0) break
      // 末尾的 \r 可能是被拆开的 \r\n，等下一块再判断
      if (this.buffer[at] === '\r' && at === this.buffer.length - 1) break
      const width = this.buffer.startsWith('\r\n', at) ? 2 : 1
      const line = this.buffer.slice(0, at)
      this.buffer = this.buffer.slice(at + width)
      const message = this.line(line)
      if (message) out.push(message)
    }
    return out
  }

  private line(line: string): SseMessage | null {
    if (line === '') {
      const message = this.data.length
        ? { event: this.event || 'message', data: this.data.join('\n'), id: this.id }
        : null
      this.event = ''
      this.data = []
      return message
    }
    if (line.startsWith(':')) return null
    const colon = line.indexOf(':')
    const field = colon < 0 ? line : line.slice(0, colon)
    const value = colon < 0 ? '' : line.slice(colon + 1).replace(/^ /, '')
    if (field === 'data') this.data.push(value)
    else if (field === 'event') this.event = value
    else if (field === 'id') this.id = value
    return null
  }
}

export async function readSse(res: Response, onMessage: (message: SseMessage) => void): Promise<void> {
  if (!res.body) return
  const reader = res.body.getReader()
  const decoder = new TextDecoder()
  const parser = new SseParser()
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    for (const message of parser.push(decoder.decode(value, { stream: true }))) onMessage(message)
  }
}
