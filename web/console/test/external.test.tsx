// SPDX-License-Identifier: Apache-2.0
// 外部来源（2-L7）：建、放行、用在服务里；凡是看得到服务的地方，都写明会发到外部。
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it } from 'vitest'
import { choose, openApp, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'
import { targetHref, targetKey, targetText } from '../src/lib/targets.ts'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const service = (name: string) => mock.state.services.find((s) => s.name === name)
const external = (name: string) => mock.state.externals.find((s) => s.name === name)

it('列出外部来源：放行了谁、用了多少、谁在用', async () => {
  openApp('admin', '#/settings/external')
  expect(await screen.findByText('dashscope')).toBeTruthy()
  const cells = (name: string) => within(screen.getByText(name).closest('tr') as HTMLElement).getAllByRole('cell').map((c) => c.textContent)
  expect(cells('dashscope')[1]).toBe('qwen4-max、qwen4-plusOpenAI 格式')
  expect(cells('dashscope')[2]).toBe('default')
  expect(cells('dashscope')[3]).toBe('qwen4-max')
  expect(cells('dashscope')[4]).toMatch(/^1240万 \/ 5000万 token/)
  expect(cells('dashscope')[5]).toBe('没发现问题')
  expect(cells('claude')[2]).toBe('没有放行，不会发')
  expect(cells('claude')[4]).toMatch(/没有上限/)
})

it('新建：写错的存不了；放行时提醒会发到外面', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/settings/external')
  await user.click(await screen.findByRole('button', { name: '新建外部来源' }))
  const form = within(await screen.findByRole('dialog', { name: '新建外部来源' }))
  const save = form.getByRole('button', { name: '新建' })
  const type = (label: string | RegExp, value: string) => fireEvent.change(form.getByLabelText(label), { target: { value } })
  type('名字', 'dashscope')
  expect(form.getByText('已经有这个名字了。')).toBeTruthy()
  type('名字', 'ark')
  type('接口地址', 'http://ark.example/v3')
  expect(form.getByText('地址要以 https:// 开头。')).toBeTruthy()
  expect(save).toHaveProperty('disabled', true)
  type('接口地址', 'https://ark.example/v3')
  await choose(user, form.getByRole('combobox', { name: '放密钥的凭据' }), 'dashscope-key')
  type(/^能用的模型/, 'doubao\n\ndoubao\nseed')
  expect(form.getByText('一个都不选时，请求不会发出去。')).toBeTruthy()
  await user.click(form.getByRole('checkbox', { name: 'default' }))
  expect(form.getByText(/可以把请求内容发到公司外面/)).toBeTruthy()
  type('token', '1000000')
  expect(form.getByText('也就是 100万')).toBeTruthy()
  await user.click(form.getByText('单价'))
  type('doubao 的输入单价', '0.8')
  type('doubao 的输出单价', '2')
  await user.click(save)
  await waitFor(() => expect(external('ark')?.spec).toEqual({
    baseUrl: 'https://ark.example/v3', format: 'openai', secret: 'dashscope-key', models: ['doubao', 'seed'], projects: ['default'], monthlyLimit: { tokens: 1_000_000 }, prices: { doubao: { input: 0.8, output: 2 } },
  }))
})

it('收回放行；还在用的删不掉', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/settings/external')
  await screen.findByText('dashscope')
  await rowAction(user, 'dashscope', '编辑')
  const form = within(await screen.findByRole('dialog', { name: '编辑外部来源 dashscope' }))
  expect(form.getByLabelText('名字')).toHaveProperty('disabled', true)
  expect((form.getByLabelText('qwen4-max 的缓存命中单价') as HTMLInputElement).value).toBe('1.2')
  await user.click(form.getByRole('checkbox', { name: 'default' }))
  await user.click(form.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(external('dashscope')?.spec.projects).toEqual([]))
  expect(external('dashscope')?.spec.monthlyLimit).toEqual({ tokens: 50_000_000 })
  expect(external('dashscope')?.spec.prices).toEqual({ 'qwen4-max': { input: 6, cachedInput: 1.2, output: 24 } })
  await rowAction(user, 'dashscope', '删除')
  expect(within(await screen.findByRole('alertdialog')).getByText(/服务 qwen4-max 还在用它/)).toBeTruthy()
})

it('运维只看得到放行了自己项目的，改不了', async () => {
  openApp('zhang', '#/settings/external')
  expect(await screen.findByText('dashscope')).toBeTruthy()
  expect(screen.queryByText('claude')).toBeNull()
  expect(screen.getByRole('button', { name: '新建外部来源' })).toHaveProperty('disabled', true)
})

it('放进分流和备用目标；忙时发不发，没动过就保持原样', async () => {
  const user = userEvent.setup()
  const { unmount } = openApp('zhang', '#/services')
  await rowAction(user, 'qwen4', '调整分流')
  const dialog = within(await screen.findByRole('dialog', { name: '调整分流：qwen4' }))
  expect(dialog.queryByRole('slider', { name: /外部/ })).toBeNull()
  expect(dialog.queryByText(/内容会发到公司外面/)).toBeNull()
  await choose(user, dialog.getByRole('combobox', { name: '加一个外部模型' }), '外部 dashscope · qwen4-plus')
  fireEvent.change(dialog.getByRole('slider', { name: '外部 dashscope · qwen4-plus 的权重' }), { target: { value: '25' } })
  await choose(user, dialog.getByRole('combobox', { name: '加一个备用目标' }), '外部 dashscope · qwen4-max')
  expect(dialog.getByText('请求的内容会发到公司外面：dashscope。')).toBeTruthy()
  await user.click(dialog.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(service('qwen4')?.spec.targets).toEqual([{ deployment: 'qwen4-35b-a3b', weight: 100 }, { external: 'dashscope', model: 'qwen4-plus', weight: 25 }]))
  expect(service('qwen4')?.spec.fallback).toEqual([{ external: 'dashscope', model: 'qwen4-max' }])
  await waitFor(() => expect(screen.getByText('qwen4', { selector: 'code' }).closest('tr')?.textContent).toMatch(/会发到外部.*外部 dashscope · qwen4-plus 20%.*备用：外部 dashscope · qwen4-max/))

  const [mixed] = service('qwen4')?.spec.fallback ?? []
  if (mixed) mixed.onOverload = true
  unmount()
  openApp('zhang', '#/services?q=qwen4')
  await rowAction(user, 'qwen4', '调整分流')
  const again = within(await screen.findByRole('dialog', { name: '调整分流：qwen4' }))
  const busy = () => again.getByRole('checkbox', { name: '自己的部署只是忙不过来时，也发到外部' })
  expect(busy().getAttribute('aria-checked')).toBe('false') // 只有一个写了
  await user.click(again.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(calls.filter((c) => c.method === 'PUT')).toHaveLength(2))
  expect(service('qwen4')?.spec.fallback).toEqual([{ external: 'dashscope', model: 'qwen4-max', onOverload: true }])
  expect(service('qwen4')?.spec.targets?.[1]).toEqual({ external: 'dashscope', model: 'qwen4-plus', weight: 25 })
})

it('只有外部模型时，没有“忙时也发”可选', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/services')
  await rowAction(user, 'qwen4-max', '调整分流')
  const dialog = within(await screen.findByRole('dialog', { name: '调整分流：qwen4-max' }))
  expect(dialog.getByText('请求的内容会发到公司外面：dashscope。')).toBeTruthy()
  expect(dialog.queryByRole('checkbox')).toBeNull()
  fireEvent.change(dialog.getByRole('slider', { name: 'qwen4-35b-a3b 的权重' }), { target: { value: '10' } })
  expect(dialog.getByRole('checkbox', { name: /忙不过来时，也发到外部/ })).toBeTruthy()
})

it('没有放行的项目选不到', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/services')
  await screen.findByText('asr')
  await rowAction(user, 'asr', '调整分流')
  const dialog = within(await screen.findByRole('dialog', { name: '调整分流：asr' }))
  expect(dialog.queryByRole('combobox', { name: '加一个外部模型' })).toBeNull()
})

it('使用者在服务、体验、我的密钥里都看得到会发到外部', async () => {
  const seen = async (hash: string, find: () => Promise<unknown>) => {
    const { unmount } = openApp('lin', hash)
    expect(await find()).toBeTruthy()
    unmount()
  }
  await seen('#/services', async () => within((await screen.findByText('qwen4-max')).closest('tr') as HTMLElement).getByText('会发到外部'))
  await seen('#/playground?service=qwen4-max', () => screen.findByText(/^会发到外部：这个服务可能把请求交给公司外面/))
  await seen('#/my-keys', () => screen.findByText(/对话，.*会发到外部/))
  openApp('lin', '#/playground?service=qwen4')
  await screen.findByRole('textbox', { name: /消息|内容/ })
  expect(screen.queryByText(/^会发到外部/)).toBeNull()
})

it('体验页写明由外部来源处理', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/playground?service=qwen4-max')
  await user.type(await screen.findByRole('textbox', { name: /消息|内容/ }), '你好')
  await user.click(screen.getByRole('button', { name: '发送' }))
  await waitFor(() => expect(screen.getByTestId('handled-by').textContent).toMatch(/由 qwen4-max → 外部来源 dashscope 处理，内容发到了公司外面/))
})

it('用量按服务、按部署看都标出来', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/usage')
  const name = async (text: string) => (await screen.findByText((_, x) => x?.tagName === 'TD' && Boolean(x.textContent?.startsWith(text)))).textContent
  await user.click(await screen.findByRole('button', { name: '服务' }))
  expect(await name('qwen4-max')).toBe('qwen4-max会发到外部')
  await user.click(screen.getByRole('button', { name: '部署' }))
  expect(await name('外部来源')).toBe('外部来源 dashscope会发到外部')
})

it('目标的名字和链接', () => {
  expect(targetKey({ external: 'ark', model: 'a' })).toBe('外部 ark · a')
  expect(targetKey({ deployment: 'a', adapter: 'b' })).toBe('a · b')
  expect([targetText('external/ark'), targetText('demo')]).toEqual(['外部来源 ark', 'demo'])
  expect([targetHref('external/ark'), targetHref('demo')]).toEqual(['#/settings/external', '#/deployments/demo'])
})
