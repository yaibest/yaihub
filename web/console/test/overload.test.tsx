// SPDX-License-Identifier: Apache-2.0
// 过载保护和请求优先级（2-M1、2-M2）：部署设上限、服务设排队、密钥设先后；忙不过来时看得出来。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it } from 'vitest'
import { choose, fact, openApp, panel, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'
import { toYaml } from '../src/pages/Deployment.tsx'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const service = (name: string) => mock.state.services.find((s) => s.name === name)
const deployment = (name: string) => mock.state.deployments.find((d) => d.name === name)
const sent = (method: string, path: string) => calls.findLast((c) => c.method === method && c.path === path)?.body as Record<string, unknown> | undefined

it('部署：填入建议值，保存了才生效，不产生新修订', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/deployments/qwen4-35b-a3b/capacity')
  await waitFor(() => expect(fact(screen, '同时处理')).toBe('每个副本 48 个请求'))
  const box = await panel('过载保护')
  expect((box.getByLabelText('每个副本同时处理几个请求') as HTMLInputElement).value).toBe('48')
  expect(box.getByText(/^建议 64 个/).textContent).toMatch(/的压测里，超过它就达不到延迟目标/)
  expect((box.getByRole('button', { name: '保存' }) as HTMLButtonElement).disabled).toBe(true)
  await user.click(box.getByRole('button', { name: '填入建议值' }))
  expect(deployment('qwen4-35b-a3b')?.maxInflight).toBe(48)
  await user.click(box.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(deployment('qwen4-35b-a3b')?.maxInflight).toBe(64))
  await waitFor(() => expect(fact(screen, '同时处理')).toBe('每个副本 64 个请求'))
  expect(deployment('qwen4-35b-a3b')?.revision).toBe(3)
  const again = await panel('过载保护')
  expect(again.queryByRole('button', { name: '填入建议值' })).toBeNull()
  await user.clear(again.getByLabelText('每个副本同时处理几个请求'))
  await user.click(again.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(deployment('qwen4-35b-a3b')?.maxInflight).toBe(0))
  await waitFor(() => expect(screen.queryByText('同时处理', { selector: 'dt' })).toBeNull())
})

it('没有压到上限的不给建议；没压测过的先压测；图片生成也能设', async () => {
  const b = mock.state.benchmarks.find((x) => x.deployment === 'qwen4-35b-a3b' && x.capacity)
  if (b?.capacity) b.capacity.lowerBound = true
  const first = openApp('zhang', '#/deployments/qwen4-35b-a3b/capacity')
  const box = await panel('过载保护')
  expect(box.getByText(/没有建议值/).textContent).toMatch(/没有压到上限，只知道不低于 64。请把最大并发调大，再压一次/)
  expect(box.queryByRole('button', { name: '填入建议值' })).toBeNull()
  first.unmount()
  const second = openApp('zhang', '#/deployments/glm-5.3-flash/capacity')
  expect((await panel('过载保护')).getByText('压测一次，就能给出建议值。')).toBeTruthy()
  second.unmount()
  openApp('viewer', '#/deployments/flux.2-klein-4b/capacity')
  const image = await panel('过载保护')
  expect(image.queryByText(/压测一次/)).toBeNull()
  expect((image.getByRole('button', { name: '保存' }) as HTMLButtonElement).disabled).toBe(true)
})

it('部署表单和 YAML 都带着它', async () => {
  const user = userEvent.setup()
  const d = deployment('qwen4-35b-a3b')
  if (d) expect(toYaml(d)).toContain('maxInflight: 48')
  openApp('zhang', '#/deploy-edit/qwen4-35b-a3b')
  const input = await screen.findByLabelText('每个副本同时处理的请求数') as HTMLInputElement
  expect(input.value).toBe('48')
  await user.clear(input)
  await user.type(input, '32')
  await user.click(screen.getByRole('button', { name: /保存/ }))
  await waitFor(() => expect(sent('PUT', '/deployments/qwen4-35b-a3b')?.maxInflight).toBe(32))
})

it('服务：最多排几个、排多久；清空就是默认', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/services')
  await rowAction(user, 'qwen4', '调整分流')
  const dialog = within(await screen.findByRole('dialog', { name: '调整分流：qwen4' }))
  await user.click(dialog.getByText('排队和超时'))
  await user.type(dialog.getByLabelText('最多几个在排队'), '0')
  await user.type(dialog.getByLabelText('最多排多久'), '20s')
  await user.click(dialog.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(service('qwen4')?.spec).toMatchObject({ maxQueue: 0, queueTimeout: '20s' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
  await rowAction(user, 'qwen4', '调整分流')
  const again = within(await screen.findByRole('dialog', { name: '调整分流：qwen4' }))
  expect((again.getByLabelText('最多几个在排队') as HTMLInputElement).value).toBe('0')
  await user.clear(again.getByLabelText('最多几个在排队'))
  await user.clear(again.getByLabelText('最多排多久'))
  await user.click(again.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(service('qwen4')?.spec.maxQueue).toBeUndefined())
  expect(service('qwen4')?.spec.queueTimeout).toBeUndefined()
})

it('正在拒绝请求的服务，列表里写明从什么时候开始', async () => {
  const s = service('chat-default')
  if (s) s.overloadedSince = new Date(Date.now() - 330_000).toISOString()
  openApp('viewer', '#/services')
  expect((await screen.findByText(/^忙不过来/)).textContent).toBe('忙不过来，5 分钟前开始拒绝请求')
})

it('密钥的请求优先级：高只有管理员能设，设好的别人可以留着', async () => {
  const user = userEvent.setup()
  const admin = openApp('admin', '#/keys')
  expect(await screen.findByText('请求优先级低')).toBeTruthy() // 知识库
  await rowAction(user, '客服系统', '编辑')
  const dialog = within(await screen.findByRole('dialog', { name: '编辑 客服系统' }))
  await choose(user, dialog.getByRole('combobox', { name: '请求优先级' }), '高')
  await user.click(dialog.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(sent('PUT', '/api-keys/k1')?.priority).toBe('high'))
  admin.unmount()

  openApp('mei', '#/keys')
  await user.click(await screen.findByRole('button', { name: '新建密钥' }))
  const made = within(await screen.findByRole('dialog', { name: '新建 API 密钥' }))
  await user.type(made.getByLabelText('名称'), '夜间批量')
  await user.click(made.getByRole('combobox', { name: '请求优先级' }))
  expect((await screen.findAllByRole('option')).map((o) => o.textContent)).toEqual(['普通', '低'])
  expect(made.getByText(/“高”要管理员来设/)).toBeTruthy()
  await user.click(screen.getByRole('option', { name: '低' }))
  await user.click(made.getByRole('button', { name: '创建' }))
  await waitFor(() => expect(sent('POST', '/api-keys')?.priority).toBe('low'))
})

it('用量里被拒绝的单独列；没有就不出现', async () => {
  const user = userEvent.setup()
  const all = openApp('zhang', '#/usage')
  expect((await screen.findByText(/^被拒绝 \d+ 次，不算在里面$/)).parentElement?.textContent).toMatch(/^错误率/)
  expect(await screen.findByRole('columnheader', { name: '被拒绝' })).toBeTruthy()
  await choose(user, screen.getByRole('combobox', { name: '服务' }), 'embed')
  await waitFor(() => expect(screen.queryByText(/不算在里面/)).toBeNull())
  expect(screen.queryByRole('columnheader', { name: '被拒绝' })).toBeNull()
  all.unmount()
})

it('失败的请求写明是忙不过来，排了多久', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/requests')
  const row = (await screen.findAllByText('忙不过来'))[0]?.closest('tr') as HTMLElement
  await user.click(within(row).getAllByRole('link').at(-1) as HTMLElement)
  expect((await screen.findByText('停在这一步')).closest('tr')?.textContent).toMatch(/^排队.*10 秒/)
  expect(screen.getByText(/副本都在处理上限那么多的请求/)).toBeTruthy()
})
