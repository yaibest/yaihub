// SPDX-License-Identifier: Apache-2.0
// 内部成本（2-L5）：服务的单价、用量里的成本、按成本定额度、货币。没填单价时哪里都不出现。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { openApp, panel, row, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'
import { fromPriceForm, priceText, toPriceForm } from '../src/lib/price.ts'
import { money } from '../src/lib/format.ts'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const writes = () => calls.filter((c) => c.method !== 'GET').map((c) => [c.method, c.path, c.body])
const service = (name: string) => mock.state.services.find((s) => s.name === name)
const heads = () => screen.getAllByRole('columnheader').map((h) => h.textContent)
/** 哪个服务都没填单价。 */
const free = () => {
  for (const s of mock.state.services) s.spec.price = undefined
  for (const p of mock.state.projects) if (p.quota) p.quota.cost = undefined
}

describe('单价的写法', () => {
  it('没填的项不写；缓存命中填 0 是不要钱，空着是和输入一样', () => {
    expect(priceText({ input: 2, cachedInput: 0, output: 8.25 }, '元')).toBe('输入 2、缓存命中 0、输出 8.25 元/百万 token')
    expect(priceText({ input: 0.00015, image: 0.2 }, 'USD')).toBe('输入 0.00015 USD/百万 token；0.2 USD/张')
    expect([priceText(undefined, '元'), priceText({}, '元')]).toEqual(['', ''])
    expect(fromPriceForm(toPriceForm({ input: 2, cachedInput: 0, output: 8 }))).toEqual({ input: 2, cachedInput: 0, output: 8 })
    expect(fromPriceForm({ input: '2', cachedInput: ' ', output: '-1', image: 'x' })).toEqual({ input: 2 })
    expect(fromPriceForm(toPriceForm(undefined))).toBeUndefined()
    expect(fromPriceForm({ input: '', cachedInput: '0', output: '', image: '' })).toBeUndefined()
  })
  it('小数目不写成 0', () => {
    expect([12_345_678, 12.345, 0.012345, 0.0000071, 0].map(money)).toEqual(['1234.6万', '12.35', '0.0123', '0.0000071', '0'])
  })
})

describe('服务', () => {
  it('列表里写单价；改的时候分流和别的设置不变，清空就去掉', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/services')
    expect(await screen.findByText('输入 2、缓存命中 0.5、输出 8 元/百万 token')).toBeTruthy()
    expect(screen.getByText('0.06 元/张')).toBeTruthy()
    const before = structuredClone(service('chat-default')?.spec)
    await rowAction(user, 'chat-default', '单价')
    const dialog = within(await screen.findByRole('dialog', { name: '单价：chat-default' }))
    expect(dialog.queryByLabelText('每张图片（元）')).toBeNull()
    await user.type(dialog.getByLabelText('每百万输入 token（元）'), '1.5')
    await user.type(dialog.getByLabelText('每百万输出 token（元）'), '6')
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(service('chat-default')?.spec).toEqual({ ...before, price: { input: 1.5, output: 6 } }))
    expect(await screen.findByText('输入 1.5、输出 6 元/百万 token')).toBeTruthy()

    await rowAction(user, 'image', '单价')
    const image = within(await screen.findByRole('dialog', { name: '单价：image' }))
    expect(image.queryByLabelText('每百万输入 token（元）')).toBeNull()
    await user.clear(image.getByLabelText('每张图片（元）'))
    await user.click(image.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(service('image')?.spec.price).toBeUndefined())
  })
  it('使用者看得到单价，改不了', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/services')
    expect(await screen.findByText('输入 2、缓存命中 0.5、输出 8 元/百万 token')).toBeTruthy()
    await user.click(screen.getByRole('button', { name: 'qwen4 的操作' }))
    await screen.findByRole('menuitem', { name: '调用代码' })
    expect(screen.queryByRole('menuitem', { name: '单价' })).toBeNull()
  })
  it('语音服务说明什么时候算不出来', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/services')
    await screen.findByText('asr', { selector: 'code' })
    await rowAction(user, 'asr', '单价')
    expect(within(await screen.findByRole('dialog', { name: '单价：asr' })).getByText(/要引擎报告了 token 数/)).toBeTruthy()
  })
})

describe('用量', () => {
  it('有单价的写成本，没有的是横线', async () => {
    openApp('admin', '#/usage')
    const box = await panel('谁用得多')
    await box.findByText('知识库')
    const at = heads().indexOf('成本（元）')
    expect(at).toBeGreaterThan(0)
    expect(row(box, '客服系统')[at]).toMatch(/^[\d.,万]+$/)
    expect(row(box, '知识库')[at]).toBe('—')
    expect(screen.getByText('按请求当时的单价')).toBeTruthy()
  })
  it('都没填单价时，用量、我的密钥和额度里都没有成本', async () => {
    const user = userEvent.setup()
    free()
    const page = openApp('admin', '#/usage')
    await (await panel('谁用得多')).findByText('知识库')
    expect(document.body.textContent).not.toContain('成本')
    page.unmount()
    const mine = openApp('lin', '#/my-keys')
    await screen.findByText('近 30 天，包括体验页')
    expect(document.body.textContent).not.toContain('成本')
    mine.unmount()
    openApp('admin', '#/keys')
    await screen.findByText('知识库', { selector: 'td' })
    await rowAction(user, '知识库', '编辑')
    const dialog = within(await screen.findByRole('dialog', { name: '编辑 知识库' }))
    expect(dialog.getByLabelText('一共多少张图片')).toBeTruthy()
    expect(dialog.queryByLabelText(/一共多少成本/)).toBeNull()
  })
})

describe('额度和货币', () => {
  it('按成本定额度，可以写小数；货币跟着设置走', async () => {
    const user = userEvent.setup()
    mock.state.settings.currency = 'USD'
    openApp('admin', '#/projects/speech')
    await user.click(await screen.findByRole('button', { name: '编辑' }))
    const dialog = within(await screen.findByRole('dialog', { name: '编辑项目 speech' }))
    const input = await dialog.findByLabelText('一共多少成本（USD）')
    await user.clear(input)
    await user.type(input, '99.5')
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(mock.state.projects.find((p) => p.name === 'speech')?.quota).toMatchObject({ period: 'month', tokens: 0, cost: 99.5 }))
    expect(await screen.findByText('0 / 99.5 USD')).toBeTruthy()
  })
  it('使用者看得到项目的成本额度还剩多少', async () => {
    openApp('lin', '#/my-keys')
    const mine = await panel('我的额度')
    expect(mine.getByText('486.3 / 1,200 元')).toBeTruthy()
    expect(mine.getByRole('meter', { name: '整个 default 项目已用的成本' })).toBeTruthy()
  })
  it('改货币，别的设置原样带上', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/settings/platform')
    await user.type(await screen.findByLabelText('货币'), 'CNY')
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(mock.state.settings).toMatchObject({ currency: 'CNY', gatewayAddress: 'https://ai.corp:8000', shapeRetentionDays: 7 })
  })
})
