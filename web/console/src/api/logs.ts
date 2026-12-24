// SPDX-License-Identifier: Apache-2.0
import { buildUrl } from './client.ts'
import { getToken } from './session.ts'
import type { LogLine } from './types.ts'

export type LogState = 'connecting' | 'open' | 'closed'

export interface LogQuery {
  replica?: string
  tail?: number
  follow?: boolean
}

/** 浏览器的 WebSocket 不能带请求头，令牌放进子协议列表。 */
export const logProtocols = (token: string): string[] => ['yaihub', `bearer.${token}`]

export function openLogs(
  deployment: string,
  query: LogQuery,
  onLine: (line: LogLine) => void,
  onState: (state: LogState) => void,
): () => void {
  const url = new URL(buildUrl('/deployments/{name}/logs', { name: deployment }, query), location.href)
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
  const socket = new WebSocket(url, logProtocols(getToken() ?? ''))
  let stopped = false
  socket.onopen = () => onState('open')
  socket.onmessage = (event: MessageEvent<string>) => {
    if (stopped) return
    try {
      onLine(JSON.parse(event.data) as LogLine)
    } catch {
      // 不是 LogLine，忽略
    }
  }
  socket.onclose = () => {
    if (!stopped) onState('closed')
  }
  return () => {
    stopped = true
    socket.close()
  }
}
