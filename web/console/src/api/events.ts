// SPDX-License-Identifier: Apache-2.0
// 事件订阅：断线后自动重连。界面收到事件就刷新正在显示的数据。
import { buildUrl, send } from './client.ts'
import { readSse } from './sse.ts'
import { getToken } from './session.ts'
import type { PlatformEvent } from './types.ts'

const MAX_WAIT_MS = 30_000

export function subscribeEvents(onEvent: (event: PlatformEvent) => void): () => void {
  const abort = new AbortController()
  const run = async () => {
    let wait = 1000
    while (!abort.signal.aborted && getToken()) {
      try {
        const res = await send(buildUrl('/events', undefined, { watch: true }), {
          headers: { Accept: 'text/event-stream' },
          signal: abort.signal,
        })
        wait = 1000
        await readSse(res, (message) => {
          try {
            onEvent(JSON.parse(message.data) as PlatformEvent)
          } catch {
            // 心跳或无法解析的消息，忽略
          }
        })
      } catch {
        // 断线：下面等一会儿再连；期间靠定时刷新
      }
      if (abort.signal.aborted) return
      await new Promise((resolve) => setTimeout(resolve, wait))
      wait = Math.min(wait * 2, MAX_WAIT_MS)
    }
  }
  void run()
  return () => abort.abort()
}
