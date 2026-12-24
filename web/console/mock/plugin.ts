// SPDX-License-Identifier: Apache-2.0
// 把假控制面挂到 Vite 的开发和预览服务器上：vite --mode mock。
import type { IncomingMessage, Server, ServerResponse } from 'node:http'
import type { Http2SecureServer } from 'node:http2'
import type { Duplex } from 'node:stream'
import type { Plugin } from 'vite'
import { WebSocketServer } from 'ws'
import { createMock, type Mock } from './server.ts'

async function answer(mock: Mock, req: IncomingMessage, res: ServerResponse): Promise<void> {
  const chunks: Buffer[] = []
  for await (const chunk of req) chunks.push(chunk as Buffer)
  const headers = new Headers()
  for (const [key, value] of Object.entries(req.headers)) if (typeof value === 'string' && !key.startsWith(':')) headers.set(key, value)
  const response = await mock.handle(new Request(`http://mock${req.url ?? '/'}`, {
    method: req.method, headers, body: chunks.length ? Buffer.concat(chunks) : undefined,
  }))
  res.writeHead(response.status, Object.fromEntries(response.headers))
  if (!response.body) return void res.end()
  const reader = response.body.getReader()
  res.on('close', () => void reader.cancel().catch(() => undefined))
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    res.write(value)
  }
  res.end()
}

function attachLogs(mock: Mock, server: Server | Http2SecureServer | null): void {
  const sockets = new WebSocketServer({ noServer: true, handleProtocols: () => 'yaihub' })
  server?.on('upgrade', (req: IncomingMessage, socket: Duplex, head: Buffer) => {
    const url = new URL(req.url ?? '/', 'http://mock')
    const match = /^\/api\/v1\/deployments\/([^/]+)\/logs$/.exec(url.pathname)
    if (!match?.[1]) return // 其他升级请求（热更新）由 Vite 处理
    const protocols = (req.headers['sec-websocket-protocol'] ?? '').split(',').map((p) => p.trim())
    const token = protocols.find((p) => p.startsWith('bearer.'))?.slice('bearer.'.length) ?? ''
    if (!protocols.includes('yaihub') || !mock.authorized(token)) {
      socket.end('HTTP/1.1 401 Unauthorized\r\n\r\n')
      return
    }
    const name = decodeURIComponent(match[1])
    sockets.handleUpgrade(req, socket, head, (ws) => {
      const lines = mock.logs(name, url.searchParams.get('replica'))
      for (const line of lines) ws.send(JSON.stringify(line))
      if (url.searchParams.get('follow') !== 'true') return ws.close()
      let i = 0
      const timer = setInterval(() => {
        const line = lines.at(-1)
        if (line) ws.send(JSON.stringify({ ...line, time: new Date().toISOString().slice(11, 23), text: `INFO [loggers.py] 心跳 ${++i}` }))
      }, 2000)
      ws.on('close', () => clearInterval(timer))
    })
  })
}

export function mockPlugin(): Plugin {
  const mock = createMock({ delay: 150 })
  const middleware = (req: IncomingMessage, res: ServerResponse, next: (error?: unknown) => void) => {
    if (!req.url?.startsWith('/api/v1/')) return next()
    answer(mock, req, res).catch(next)
  }
  return {
    name: 'yaihub-mock',
    configureServer(server) {
      server.middlewares.use(middleware)
      attachLogs(mock, server.httpServer)
    },
    configurePreviewServer(server) {
      server.middlewares.use(middleware)
      attachLogs(mock, server.httpServer)
    },
  }
}
