// SPDX-License-Identifier: Apache-2.0
// 访问日志和追踪的设置（2-K7）。
import { fireEvent, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it } from 'vitest'
import type { Mock } from '../mock/server.ts'
import { choose, openApp, useMockServer, type Call } from './helpers.tsx'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const type = (label: string | RegExp, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })

it('默认都关着；打开后保存，再检查能否连上', async () => {
  mock.state.settings = { version: 1, env: {} }
  mock.state.secrets = [...mock.state.secrets, { name: 'otel', type: 'token' } as (typeof mock.state.secrets)[number]]
  const user = userEvent.setup()
  openApp('admin', '#/settings')
  const log = await screen.findByRole('checkbox', { name: '网关把全部请求写到标准输出' })
  expect(log.getAttribute('aria-checked') ?? String((log as HTMLInputElement).checked)).toBe('false')
  expect(screen.queryByLabelText(/抽多少来记/)).toBeNull()
  expect(screen.queryByRole('button', { name: '检查能否连上' })).toBeNull()

  await user.click(log)
  type(/追踪收集器的地址/, 'otel.corp:4318')
  expect(screen.getByText('追踪收集器的地址要以 http:// 或 https:// 开头。')).toBeTruthy()
  type(/追踪收集器的地址/, ' http://otel.corp:4318 ')
  expect(screen.getByLabelText(/抽多少来记/)).toHaveProperty('value', '10')
  for (const bad of ['101', '-1', '']) {
    type(/抽多少来记/, bad)
    expect(screen.getByText('抽多少来记要填 0–100。')).toBeTruthy()
  }
  type(/抽多少来记/, '0.5')
  await choose(user, screen.getByLabelText('Authorization 头的凭据'), 'otel')
  expect(screen.getByRole('button', { name: '检查能否连上' })).toHaveProperty('disabled', true)
  await user.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(mock.state.settings).toMatchObject({ accessLog: true, tracing: { address: 'http://otel.corp:4318', headerSecret: 'otel', percent: 0.5 } }))

  await waitFor(() => expect(screen.getByRole('button', { name: '检查能否连上' })).toHaveProperty('disabled', false))
  await user.click(screen.getByRole('button', { name: '检查能否连上' }))
  await waitFor(() => expect(calls.find((c) => c.path === '/settings/test')?.body).toEqual({ target: 'tracing' }))
})

it('0 是只记调用方带来的，打开设置时不变成默认值；清空地址就是关掉', async () => {
  mock.state.settings = { version: 1, env: {}, accessLog: true, tracing: { address: 'http://otel.corp:4318' } }
  const user = userEvent.setup()
  openApp('admin', '#/settings')
  expect(await screen.findByLabelText(/抽多少来记/)).toHaveProperty('value', '0')
  type(/追踪收集器的地址/, '')
  await user.click(screen.getByRole('checkbox', { name: '网关把全部请求写到标准输出' }))
  await user.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(mock.state.settings.version).toBeGreaterThan(1))
  expect(mock.state.settings.accessLog).toBeUndefined()
  expect(mock.state.settings.tracing).toBeUndefined()
})
