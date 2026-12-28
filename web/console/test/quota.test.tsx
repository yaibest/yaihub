// SPDX-License-Identifier: Apache-2.0
// 额度（2-L3）：项目、个人、密钥三层各在哪里定、用了多少；断开的网关；时区。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { choose, confirmBox, fact, openApp, panel, row, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'
import { fromQuotaForm, quotaText, toQuotaForm } from '../src/ui/quota.tsx'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const writes = () => calls.filter((c) => c.method !== 'GET').map((c) => [c.method, c.path, c.body])
const fill = async (user: ReturnType<typeof userEvent.setup>, input: HTMLElement, value: string) => {
  await user.clear(input)
  await user.type(input, value)
}
const item = async (name: string) => within((await screen.findByText(name, { selector: 'b' })).closest('.item') as HTMLElement)
const project = (name: string) => mock.state.projects.find((p) => p.name === name)

describe('额度的写法', () => {
  it('没填的不写，全空就是不限', () => {
    expect(quotaText({ period: 'month', tokens: 1_000_000, images: 3, cost: 12.5 }, '元')).toBe('每月 100万 token，3 张图片，成本 12.5 元')
    expect(quotaText({ period: 'day', requests: 20 }, '元')).toBe('每天 20 个请求')
    expect([{}, undefined, null].map((q) => quotaText(q, '元'))).toEqual(['不限', '不限', '不限'])
  })
  it('几个数都是 0 就不交周期；负数和小数改成能用的', () => {
    expect(fromQuotaForm(toQuotaForm(undefined))).toEqual({})
    expect(fromQuotaForm({ period: 'day', tokens: '12.9', requests: '-3', images: '', cost: '0' })).toEqual({ period: 'day', tokens: 12, requests: 0, images: 0 })
    expect(fromQuotaForm({ period: 'month', tokens: '', requests: '', images: '', cost: '0.5' })).toEqual({ period: 'month', tokens: 0, requests: 0, images: 0, cost: 0.5 })
  })
})

describe('项目', () => {
  it('列表和详情写明用了多少；编辑时改得了', async () => {
    const user = userEvent.setup()
    const list = openApp('admin', '#/projects')
    expect((await screen.findByRole('meter', { name: '项目 default 已用的token' })).getAttribute('aria-valuenow')).toBe('42')
    expect(screen.getByRole('meter', { name: '项目 default 已用的张图片' })).toBeTruthy()
    expect(screen.getByText('快用完了')).toBeTruthy() // 图片用了 86%
    list.unmount()
    openApp('admin', '#/projects/speech')
    await waitFor(() => expect(fact(screen, '额度')).toBe('不限'))
    await user.click(screen.getByRole('button', { name: '编辑' }))
    const dialog = within(await screen.findByRole('dialog', { name: '编辑项目 speech' }))
    await fill(user, await dialog.findByLabelText('一共多少 token'), '30000000')
    expect(dialog.getByText('也就是 3000万')).toBeTruthy()
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(project('speech')?.quota).toEqual({ period: 'month', tokens: 30_000_000, requests: 0, images: 0 }))
    await waitFor(() => expect(fact(screen, '额度')).toContain('0 / 3000万 token'))
  })
  it('项目管理员定每个人的额度，再给一个人单独定；别的标记不变', async () => {
    const user = userEvent.setup()
    openApp('mei', '#/projects/speech')
    const everyone = (await screen.findByText(/每个人的额度：不限/)).closest('.item') as HTMLElement
    await user.click(within(everyone).getByRole('button'))
    const all = within(await screen.findByRole('dialog', { name: 'speech 里每个人的额度' }))
    await choose(user, all.getByLabelText('多久算一次'), '每天')
    await fill(user, all.getByLabelText('一共多少个请求'), '500')
    await user.click(all.getByRole('button', { name: '保存' }))
    await screen.findByText(/每个人的额度：每天 500 个请求/)
    expect((await item('lin')).getByText('0 / 500 个请求')).toBeTruthy()

    await user.click(await screen.findByRole('button', { name: 'mei 的操作' })) // 自己是项目管理员，单独定额度不能把这个标记弄丢
    await user.click(await screen.findByRole('menuitem', { name: '单独定额度' }))
    const one = within(await screen.findByRole('dialog', { name: 'mei 在 speech 里的额度' }))
    expect((one.getByRole('radio', { name: '和大家一样' }) as HTMLInputElement).getAttribute('aria-checked')).toBe('true')
    await user.click(one.getByRole('radio', { name: '单独定' }))
    await fill(user, one.getByLabelText('一共多少个请求'), '9000')
    await user.click(one.getByRole('button', { name: '保存' }))
    await (await item('mei')).findByText('单独定的额度：每天 9,000 个请求')

    await user.click(await screen.findByRole('button', { name: 'mei 的操作' }))
    await user.click(await screen.findByRole('menuitem', { name: '单独定额度' }))
    const back = within(await screen.findByRole('dialog', { name: 'mei 在 speech 里的额度' }))
    await user.click(back.getByRole('radio', { name: '和大家一样' }))
    await user.click(back.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(screen.queryByText(/^单独定的额度/)).toBeNull())
    expect(writes()).toEqual([
      ['PUT', '/projects/speech/person-quota', { period: 'day', tokens: 0, requests: 500, images: 0 }],
      ['PUT', '/projects/speech/members/mei', { admin: true, disabled: false, quota: { period: 'day', tokens: 0, requests: 9000, images: 0 } }],
      ['PUT', '/projects/speech/members/mei', { admin: true, disabled: false }],
    ])
  })
  it('改成员别的标记时，单独定的额度原样带上', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/projects/default')
    await (await item('mei')).findByText(/单独定的额度：每月 8000万 token/)
    await rowAction(user, 'mei', '设为项目管理员')
    await waitFor(() => expect(writes()).toEqual([['PUT', '/projects/default/members/mei', { admin: true, disabled: false, quota: { period: 'month', tokens: 80_000_000 } }]]))
    await user.click(await screen.findByRole('button', { name: 'mei 的操作' }))
    await user.click(await screen.findByRole('menuitem', { name: '在这个项目里停用' }))
    await user.click((await confirmBox('在 default 里停用 mei？')).getByRole('button', { name: '停用' }))
    await waitFor(() => expect(writes()[1]).toEqual(['PUT', '/projects/default/members/mei', { admin: true, disabled: true, quota: { period: 'month', tokens: 80_000_000 } }]))
  })
})

describe('密钥', () => {
  it('列表里和每分钟的限额写在一起；编辑时改', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/keys')
    await screen.findByText('客服系统', { selector: 'td' })
    expect(row(screen, '客服系统').join()).toMatch(/6,000 请求\/分钟.*2180万 \/ 5000万 token今天，\d\d\/\d\d 00:00 重新算/)
    expect(row(screen, '知识库').join()).toContain('不限')
    expect(row(screen, /林的笔记本/).join()).not.toContain('不限') // 只设了额度
    await rowAction(user, '知识库', '编辑')
    const dialog = within(await screen.findByRole('dialog', { name: '编辑 知识库' }))
    await fill(user, dialog.getByLabelText('一共多少张图片'), '40')
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(mock.state.keys.find((k) => k.name === '知识库')?.quota).toEqual({ period: 'month', tokens: 0, requests: 0, images: 40 }))
  })
  it('使用者看得到三层各剩多少，能改自己密钥的', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    const mine = await panel('我的额度')
    for (const name of ['我在 default 里已用的token', '整个 default 项目已用的token', '密钥 林的笔记本已用的个请求']) expect(mine.getByRole('meter', { name })).toBeTruthy()
    expect(mine.getAllByText('快用完了')).toHaveLength(2)
    await rowAction(user, '林的笔记本', '改额度')
    const dialog = within(await screen.findByRole('dialog', { name: '林的笔记本 的额度' }))
    await fill(user, dialog.getByLabelText('一共多少个请求'), '40')
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(mine.getByText('已用完')).toBeTruthy()) // 已经用了 42 个
    await user.click(screen.getByRole('button', { name: '新建密钥' }))
    const made = within(await screen.findByRole('dialog', { name: '新建密钥' }))
    await user.type(made.getByLabelText('名称'), '脚本')
    await user.click(made.getByRole('checkbox', { name: /给这把密钥定额度/ }))
    await choose(user, made.getByLabelText('多久算一次'), '每天')
    await fill(user, made.getByLabelText('一共多少 token'), '100000')
    await user.click(made.getByRole('button', { name: '创建' }))
    await screen.findByRole('dialog', { name: '密钥已创建' })
    expect(writes()).toEqual([
      ['PUT', '/me/api-keys/k5/quota', { period: 'day', tokens: 0, requests: 40, images: 0 }],
      ['POST', '/me/api-keys', { name: '脚本', project: 'default', services: [], days: 90, quota: { period: 'day', tokens: 100_000, requests: 0, images: 0 } }],
    ])
  })
  it('都没有设额度时，不显示这一块', async () => {
    for (const p of mock.state.projects) Object.assign(p, { quota: undefined, quotaUsed: undefined, personQuota: undefined })
    mock.state.people = {}
    for (const k of mock.state.keys) Object.assign(k, { quota: undefined, quotaUsed: undefined })
    openApp('lin', '#/my-keys')
    await screen.findByText('近 30 天，包括体验页')
    expect(calls.some((c) => c.path === '/me/usage')).toBe(true)
    expect(screen.queryByRole('heading', { name: '我的额度' })).toBeNull()
  })
})

describe('系统设置', () => {
  it('断开的网关说明后果，确认后移除；在线的不能移除', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/settings/platform')
    const gone = await item('gw-2')
    expect(gone.getByText('断开了')).toBeTruthy()
    expect((await item('gw-1')).queryByRole('button')).toBeNull()
    await user.click(gone.getByRole('button', { name: '移除' }))
    await user.click((await confirmBox('移除网关 gw-2？')).getByRole('button', { name: '移除' }))
    await waitFor(() => expect(screen.queryByText('gw-2')).toBeNull())
    expect(writes()).toEqual([['DELETE', '/gateways/gw-2', undefined]])
  })
  it('改时区，别的设置原样带上', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/settings/platform')
    await user.type(await screen.findByLabelText('时区'), 'Europe/Berlin')
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(mock.state.settings).toMatchObject({ timeZone: 'Europe/Berlin', gatewayAddress: 'https://ai.corp:8000', shapeRetentionDays: 7 }))
  })
  it('没有权限的人看得到网关，不能移除', async () => {
    openApp('viewer', '#/settings/platform')
    expect(((await item('gw-2')).getByRole('button', { name: '移除' }) as HTMLButtonElement).disabled).toBe(true)
  })
})
