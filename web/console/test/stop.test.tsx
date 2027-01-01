// SPDX-License-Identifier: Apache-2.0
// 停止和启动部署（2-M5）。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it } from 'vitest'
import { confirmBox, openApp, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const click = async (name: string) => userEvent.setup().click(await screen.findByRole('button', { name }))
const actions = () => server.calls.filter((c) => c.method === 'POST' && c.path.endsWith('/actions')).map((c) => c.body)

it('确认后停止，说明还在用它的服务；停了以后可以启动，自动扩缩的设置还在', async () => {
  openApp('admin', '#/deployments/qwen4-35b-a3b')
  await click('停止')
  const box = await confirmBox('停止部署 qwen4-35b-a3b？')
  expect(box.getByText(/设置、修订记录和模型缓存都保留/)).toBeTruthy()
  expect(box.getByText(/在用它/)).toBeTruthy()
  expect(actions()).toEqual([])
  await userEvent.setup().click(box.getByRole('button', { name: '停止' }))
  expect(await screen.findByText(/部署已停止/)).toBeTruthy()
  expect(screen.getByText(/已停止，启动后 \d+ 个/)).toBeTruthy()
  expect(screen.queryByText('接近上限')).toBeNull()
  await click('启动')
  await waitFor(() => expect(actions()).toEqual([{ action: 'stop' }, { action: 'start' }]))
  expect(await screen.findByRole('button', { name: '停止' })).toBeTruthy()
})

it('扩缩里不能写 0，提示用“停止”', async () => {
  openApp('admin', '#/deployments/qwen3.8-27b')
  await click('扩缩')
  const box = within(await screen.findByRole('dialog', { name: '扩缩 qwen3.8-27b' }))
  const count = box.getByRole('spinbutton', { name: /副本数/ })
  await userEvent.setup().clear(count)
  await userEvent.setup().type(count, '0')
  expect(box.getByRole('status').textContent).toContain('请用部署页上的“停止”')
  expect(box.getByRole('button', { name: '保存' }).hasAttribute('disabled')).toBe(true)
})

it('列表的行菜单里也能停止', async () => {
  openApp('admin', '#/deployments')
  await userEvent.setup().click(await screen.findByRole('button', { name: 'qwen3.8-27b 的操作' }))
  await userEvent.setup().click(await screen.findByRole('menuitem', { name: '停止' }))
  expect(await confirmBox('停止部署 qwen3.8-27b？')).toBeTruthy()
})
