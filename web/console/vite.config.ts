// SPDX-License-Identifier: Apache-2.0
import { fileURLToPath } from 'node:url'
import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'
import { mockPlugin } from './mock/plugin.ts'

const at = (path: string) => fileURLToPath(new URL(path, import.meta.url))

export default defineConfig(({ mode }) => ({
  plugins: [react(), tailwindcss(), ...(mode === 'mock' ? [mockPlugin()] : [])],
  resolve: {
    alias: { '@tokens': at('../../docs/design/tokens/tokens.css'), '@': at('./src') },
  },
  server: {
    fs: { allow: [at('.'), at('../../docs/design/tokens')] },
    proxy:
      mode === 'mock'
        ? undefined
        : {
            '/api': {
              target: process.env.YAIHUB_SERVER ?? 'https://localhost:8080',
              changeOrigin: true,
              secure: false, // 开发环境允许自签名证书
              ws: true,
              rewriteWsOrigin: true, // 控制面只接受同源的 WebSocket
            },
          },
  },
  build: { outDir: 'dist', emptyOutDir: true, assetsInlineLimit: 0 },
  test: {
    environment: 'jsdom',
    include: ['test/**/*.test.{ts,tsx}'],
    setupFiles: ['test/setup.ts'],
    css: false,
  },
}))
