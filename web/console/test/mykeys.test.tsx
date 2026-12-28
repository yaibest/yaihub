// SPDX-License-Identifier: Apache-2.0
// 自助密钥（2-L2）：我的密钥、项目的开关、管理员看到的个人密钥、和 LDAP 核对。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { choose, confirmBox, openApp, panel, row, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'
import type { ApiKey } from '../src/api/types.ts'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const writes = () => calls.filter((c) => c.method !== 'GET').map((c) => [c.method, c.path, c.body])
/** 照着林的那把再放一把。 */
const copyKey = (patch: Partial<ApiKey>) => mock.state.keys.push(...mock.state.keys.filter((k) => k.id === 'k5').map((k) => ({ ...k, ...patch })))
const SECRET = 'yk_5d1c9b0e4f7a2c8d6e3b1f0a9c8d7e6f'

describe('我的密钥', () => {
  it('建一把密钥，代码里已经填好它；关掉以后哪里都看不到明文', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    await user.click(await screen.findByRole('button', { name: '新建密钥' }))
    const dialog = within(await screen.findByRole('dialog', { name: '新建密钥' }))
    await user.type(dialog.getByLabelText('名称'), '台式机')
    await choose(user, dialog.getByLabelText('有效期'), '30 天')
    await user.click(dialog.getByRole('button', { name: '创建' }))
    const made = within(await screen.findByRole('dialog', { name: '密钥已创建' }))
    expect(writes()).toEqual([['POST', '/me/api-keys', { name: '台式机', project: 'default', services: [], days: 30 }]])
    expect(made.getByText(SECRET)).toBeTruthy()
    expect(made.getByText(/^curl /).textContent).toContain(`Authorization: Bearer ${SECRET}`)
    await user.click(made.getByRole('button', { name: 'Python' }))
    expect(made.getByText(/^from openai/).textContent).toContain(`api_key="${SECRET}"`)
    await user.click(made.getByRole('button', { name: '已保存，关闭' }))
    await screen.findByText('台式机', { selector: 'td' })
    expect(document.body.textContent).not.toContain(SECRET)
  })
  it('只能选所在项目的服务；换项目后重新选', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    await user.click(await screen.findByRole('button', { name: '新建密钥' }))
    const dialog = within(await screen.findByRole('dialog', { name: '新建密钥' }))
    await user.click(dialog.getByRole('checkbox', { name: '只允许访问指定的服务' }))
    expect(dialog.getByRole('checkbox', { name: 'qwen4' })).toBeTruthy()
    await choose(user, dialog.getByLabelText('项目'), 'speech')
    expect(dialog.queryByRole('checkbox', { name: 'qwen4' })).toBeNull()
    await user.type(dialog.getByLabelText('名称'), '转写')
    expect((dialog.getByRole('button', { name: '创建' }) as HTMLButtonElement).disabled).toBe(true)
  })
  it('快到期时提醒，点一下就续期', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    await screen.findByText('你有 1 把个人密钥快到期了')
    expect(screen.getAllByText(/还有 4 天到期/).length).toBe(2)
    await user.click(screen.getByRole('button', { name: '续期 90 天' }))
    await waitFor(() => expect(screen.queryByText('你有 1 把个人密钥快到期了')).toBeNull())
    expect(writes()).toEqual([['POST', '/me/api-keys/k5/renew', { days: 90 }]])
  })
  it('续期可以选多久；吊销要确认', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    await rowAction(user, '林的笔记本', '续期')
    const dialog = within(await screen.findByRole('dialog', { name: '给 林的笔记本 续期' }))
    await choose(user, dialog.getByLabelText('从今天起多久'), '1 年')
    await user.click(dialog.getByRole('button', { name: '续期' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    await rowAction(user, '林的笔记本', '吊销')
    await user.click((await confirmBox('吊销密钥 林的笔记本？')).getByRole('button', { name: '吊销' }))
    await screen.findByText(/还没有密钥。建一把/)
    expect(writes()).toEqual([['POST', '/me/api-keys/k5/renew', { days: 365 }], ['DELETE', '/me/api-keys/k5', undefined]])
  })
  it('写出近 30 天用了多少，和每个服务的代码', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    expect((await screen.findByText('近 30 天，包括体验页')).previousElementSibling?.textContent).toMatch(/^[\d,.]+万?次$/)
    expect(calls.some((c) => c.path.startsWith('/usage?') && c.path.includes('user=lin'))).toBe(true)
    const services = await panel('能调用的服务')
    await user.click(services.getByRole('radio', { name: 'embed' }))
    expect(services.getByText(/^curl /).textContent).toContain('/v1/embeddings')
    expect(services.getByText(/^curl /).textContent).toContain('$YAIHUB_KEY')
    expect(services.getByRole('link', { name: '先在体验页试试' }).getAttribute('href')).toBe('#/playground?service=embed')
  })
  it('项目都关掉自助时说明找谁要；已有的还能续', async () => {
    for (const p of mock.state.projects) p.selfService = false
    openApp('lin', '#/my-keys')
    await screen.findByText('林的笔记本', { selector: 'td' })
    const button = screen.getByRole('button', { name: '新建密钥' }) as HTMLButtonElement
    await waitFor(() => expect(button.title).toContain('请找项目管理员要一把'))
    expect(button.disabled).toBe(true)
    expect(screen.getByRole('button', { name: '续期 90 天' })).toBeTruthy()
  })
  it('满 5 把就不能再建', async () => {
    for (let i = 0; i < 4; i++) copyKey({ id: `m${i}`, name: `第 ${i} 把` })
    const user = userEvent.setup()
    openApp('lin', '#/my-keys')
    await screen.findByText('第 3 把', { selector: 'td' })
    await user.click(screen.getByRole('button', { name: '新建密钥' }))
    const dialog = within(await screen.findByRole('dialog', { name: '新建密钥' }))
    await user.type(dialog.getByLabelText('名称'), '又一把')
    expect(dialog.getByText(/你在 default 里已经有 5 把密钥/)).toBeTruthy()
    expect((dialog.getByRole('button', { name: '创建' }) as HTMLButtonElement).disabled).toBe(true)
  })
  it('还没有加入项目时说明找谁', async () => {
    openApp('fresh', '#/my-keys')
    expect(await screen.findByRole('heading', { level: 1, name: '还没有加入任何项目' })).toBeTruthy()
  })
  it('有总览的人在总览里也看得到快到期的提醒', async () => {
    copyKey({ id: 'k9', name: '脚本', person: 'zhang' })
    openApp('zhang', '#/')
    expect(await screen.findByText('你有 1 把个人密钥快到期了')).toBeTruthy()
  })
})

describe('管理', () => {
  it('项目管理员可以关掉自助；普通成员以外的项目不能动', async () => {
    const user = userEvent.setup()
    const { unmount } = openApp('mei', '#/projects/speech')
    await user.click((await panel('成员')).getByRole('checkbox', { name: /成员可以自己建个人密钥/ }))
    await waitFor(() => expect(writes()).toEqual([['PUT', '/projects/speech/self-service', { keys: false }]]))
    unmount()
    openApp('mei', '#/projects/default')
    expect((await panel('成员')).getByRole('checkbox', { name: /成员可以自己建个人密钥/ }).getAttribute('aria-disabled')).toBe('true')
  })
  it('密钥页标出个人密钥和暂停的原因；个人密钥不能换人，也不能变成长期', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/keys')
    await screen.findByRole('table')
    const cells = row(screen, '会议转写')
    expect(cells[0]).toBe('会议转写个人')
    expect(cells[3]).toContain('已暂停wang 的账号已停用。请找管理员')
    await rowAction(user, '林的笔记本', '编辑')
    const dialog = within(await screen.findByRole('dialog'))
    expect((dialog.getByLabelText('归属人') as HTMLInputElement).disabled).toBe(true)
    const save = dialog.getByRole('button', { name: '保存' }) as HTMLButtonElement
    expect(save.disabled).toBe(false)
    await user.clear(dialog.getByLabelText('有效期至（最长 1 年）'))
    expect(save.disabled).toBe(true)
  })
  it('搜“个人”只剩个人密钥', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/keys')
    await user.type(await screen.findByLabelText(/^搜索名称/), '个人')
    await waitFor(() => expect(screen.queryByText('客服系统')).toBeNull())
    expect(screen.getByText('林的笔记本', { selector: 'td' })).toBeTruthy()
  })
  it('用户页写出密钥暂停的原因', async () => {
    for (const u of mock.state.users) if (u.name === 'zhang') u.paused = '超过 30 天没有登录'
    openApp('admin', '#/users')
    expect(await screen.findByText('个人密钥已暂停：超过 30 天没有登录')).toBeTruthy()
  })
  it('核对出来要停的人太多时，管理员确认后才停', async () => {
    mock.state.settings.identity = { ldap: { enabled: true, url: 'ldaps://ldap.corp:636', baseDn: 'dc=corp' } }
    mock.state.directory = { checkedAt: new Date().toISOString(), checked: 20, changed: 0, held: [{ user: 'lin', reason: '企业账号查不到' }, { user: 'wang', reason: '企业账号已停用' }] }
    const user = userEvent.setup()
    openApp('admin', '#/users/identity')
    await screen.findByText(/有 2 个人的密钥要停掉/)
    await user.click(screen.getByRole('button', { name: '马上核对' }))
    await waitFor(() => expect(writes()).toEqual([['POST', '/auth/ldap/check', { confirm: [] }]]))
    await user.click(await screen.findByRole('button', { name: '确认停掉这 2 个人' }))
    await user.click((await confirmBox('停掉这 2 个人的密钥？')).getByRole('button', { name: '停掉' }))
    await waitFor(() => expect(screen.queryByText(/有 2 个人的密钥要停掉/)).toBeNull())
    expect(writes()[1]).toEqual(['POST', '/auth/ldap/check', { confirm: ['lin', 'wang'] }])
  })
  it('多少天没登录就暂停，可以改，填错时不能保存', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/users/identity')
    const days = await screen.findByLabelText('多少天没有登录，就暂停他的个人密钥')
    await user.type(days, '400')
    expect(await screen.findByText('多少天没登录要填 1–365 的整数。')).toBeTruthy()
    await user.clear(days)
    await user.type(days, '60')
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(calls.find((c) => c.method === 'PUT' && c.path === '/settings')?.body).toMatchObject({ identity: { idleDays: 60 } }))
  })
})
