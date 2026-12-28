// SPDX-License-Identifier: Apache-2.0
// 备用目标（2-L6）：在服务里设、列表里看得出正在用、部署页说得出它是谁的备用。
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it } from 'vitest'
import { choose, openApp, rowAction, useMockServer } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'

let mock: Mock
beforeEach(() => ({ mock } = useMockServer()))
const service = (name: string) => mock.state.services.find((s) => s.name === name)

it('加、换顺序、移除；分到流量的部署不再是备用；别的设置不变', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/services')
  await rowAction(user, 'qwen4', '调整分流')
  const dialog = within(await screen.findByRole('dialog', { name: '调整分流：qwen4' }))
  const listed = () => dialog.queryAllByRole('listitem').map((x) => x.querySelector('[title]')?.textContent)
  expect(listed()).toEqual([])
  const add = async (name: string) => choose(user, dialog.getByRole('combobox', { name: '加一个备用目标' }), name)
  await add('glm-5.3-flash')
  await add('qwen3.8-27b · finance')
  await add('qwen3-embedding-8b')
  expect(listed()).toEqual(['glm-5.3-flash', 'qwen3.8-27b · finance', 'qwen3-embedding-8b'])
  expect(dialog.getByText(/qwen3-embedding-8b 的类型和分流的部署不同/)).toBeTruthy()
  await user.click(dialog.getByRole('button', { name: '移除备用目标 qwen3-embedding-8b' }))
  await user.click(dialog.getByRole('button', { name: '把 qwen3.8-27b · finance 往前移' }))
  expect(listed()).toEqual(['qwen3.8-27b · finance', 'glm-5.3-flash'])
  await user.click(dialog.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(service('qwen4')?.spec.fallback).toEqual([{ deployment: 'qwen3.8-27b', adapter: 'finance' }, { deployment: 'glm-5.3-flash' }]))
  expect(service('qwen4')?.spec.price?.input).toBe(2)
  await waitFor(() => expect(screen.getAllByText(/^备用：/).map((x) => x.textContent)).toContain('备用：qwen3.8-27b · finance、glm-5.3-flash'))

  await rowAction(user, 'chat-default', '调整分流')
  const other = within(await screen.findByRole('dialog', { name: '调整分流：chat-default' }))
  expect(other.getAllByRole('listitem')).toHaveLength(1)
  fireEvent.change(other.getByRole('slider', { name: 'glm-5.3-flash 的权重' }), { target: { value: '10' } })
  expect(other.queryAllByRole('listitem')).toHaveLength(0)
  await user.click(other.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(service('chat-default')?.spec.fallback).toBeUndefined())
  expect(service('chat-default')?.spec.targets).toHaveLength(3)
})

it('正在用备用目标：服务列表和总览都看得到，点得进去', async () => {
  const s = service('chat-default')
  if (s) Object.assign(s, { state: 'partial', usingFallback: { target: 'glm-5.3-flash', since: new Date(Date.now() - 330_000).toISOString() } })
  openApp('viewer', '#/overview')
  const link = (await screen.findAllByRole('link', { name: /chat-default 正在用备用目标/ }))[0]
  expect(link?.getAttribute('href')).toBe('#/services?q=chat-default')
  if (link) await userEvent.click(link)
  expect((await screen.findByText(/^正在用备用目标/)).textContent).toMatch(/正在用备用目标 glm-5\.3-flash，5 分钟前开始/)
  expect(screen.queryByText('image')).toBeNull()
})

it('部署是好的、只是接不下时，说法不一样', async () => {
  const s = service('chat-default')
  if (s) s.usingFallback = { target: 'glm-5.3-flash', busy: true, since: new Date(Date.now() - 330_000).toISOString() }
  openApp('viewer', '#/services')
  expect((await screen.findByText(/^忙不过来，多出来/)).textContent).toMatch(/多出来的转给备用目标 glm-5\.3-flash/)
})

it('部署页写明它是谁的备用，删除前提醒', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/deployments/glm-5.3-flash')
  expect(await screen.findByRole('link', { name: 'chat-default 的备用目标' })).toBeTruthy()
  await user.click(screen.getByRole('button', { name: '删除' }))
  expect(within(await screen.findByRole('alertdialog')).getByText(/服务 glm-5\.3-flash、chat-default 还在用它/)).toBeTruthy()
})
