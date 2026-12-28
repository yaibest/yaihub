// SPDX-License-Identifier: Apache-2.0
// 使用者和项目管理员看到的界面（2-L1）。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { choose, confirmBox, openApp, panel, row, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const writes = () => calls.filter((c) => c.method !== 'GET')
const menu = async () => {
  const nav = within(await screen.findByRole('navigation', { name: '主导航' }))
  const user = userEvent.setup()
  for (const b of nav.queryAllByRole('button', { expanded: false })) await user.click(b)
  return nav.getAllByRole('link').map((a) => a.textContent)
}
const item = async (name: string) => within((await panel('成员')).getByText(name, { selector: 'b' }).closest('.item') as HTMLElement)

describe('使用者', () => {
  it('只有用模型要的几页；不去读部署、节点和事件', async () => {
    const { unmount } = openApp('lin', '#/')
    expect(await screen.findByRole('heading', { level: 1, name: '我的密钥' })).toBeTruthy()
    // 落地页也在菜单里亮着
    expect(screen.getByRole('link', { name: '我的密钥', current: 'page' })).toBeTruthy()
    expect(await menu()).toEqual(['服务', '体验', '我的密钥', '用量', '请求记录'])
    expect(screen.queryByRole('button', { name: /需要处理/ })).toBeNull()
    expect(screen.queryByText('加速卡')).toBeNull()
    unmount()
    openApp('lin', '#/services')
    await screen.findByText('qwen4', { selector: 'code' })
    expect(screen.getAllByRole('columnheader').map((h) => h.textContent)).toEqual(['服务名', '项目', '类型', '状态', '操作'])
    expect(document.body.textContent).not.toContain('qwen4-35b-a3b')
    expect(calls.map((c) => c.path).filter((p) => /^\/(deployments|nodes|models|events|overview)/.test(p))).toEqual([])
  })
  it('服务的菜单里只有调用代码和体验', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/services')
    await user.click(await screen.findByRole('button', { name: 'qwen4 的操作' }))
    expect((await screen.findAllByRole('menuitem')).map((m) => m.textContent)).toEqual(['调用代码', '体验'])
  })
  it('搜索里只有页面和服务', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/services')
    await user.click(await screen.findByRole('button', { name: /^搜索/ }))
    await user.type(await screen.findByPlaceholderText('搜索页面、服务'), 'qwen')
    await waitFor(() => expect(screen.getAllByRole('option').map((o) => o.textContent)).toContain('qwen4'))
    expect(screen.queryByText('节点')).toBeNull()
  })
  it.each(['#/nodes', '#/deployments/qwen4-35b-a3b', '#/keys', '#/projects/default', '#/settings', '#/hub', '#/users'])('打开 %s 时说明没有权限', async (hash) => {
    openApp('lin', hash)
    expect(await screen.findByRole('heading', { level: 1, name: '没有权限' })).toBeTruthy()
  })
  it('能用体验页，看不到由哪个副本回答；没有密钥时告诉他去哪里建', async () => {
    const user = userEvent.setup()
    openApp('lin', '#/playground?service=qwen4')
    await user.type(await screen.findByLabelText('消息'), '在吗')
    await user.click(screen.getByRole('button', { name: '发送' }))
    const by = await screen.findByTestId('handled-by')
    expect(by.textContent).toMatch(/首 token/)
    expect(by.textContent).not.toContain('副本')
    expect(within(screen.getByText(/没有就到/)).getByRole('link', { name: '我的密钥' })).toBeTruthy()
  })
  it('用量和请求记录只有自己的，不能按密钥和别人筛选', async () => {
    const { unmount } = openApp('lin', '#/usage')
    expect(await (await panel('谁用得多')).findByText('控制台体验 · lin')).toBeTruthy()
    expect(screen.queryByText('客服系统')).toBeNull()
    expect(screen.queryByLabelText('密钥')).toBeNull()
    expect(screen.queryByLabelText('使用人')).toBeNull()
    unmount()
    openApp('lin', '#/requests')
    await screen.findAllByText('控制台体验 · lin')
    expect(screen.queryByRole('columnheader', { name: '由谁处理' })).toBeNull()
    expect(screen.queryByText('知识库')).toBeNull()
  })
  it('还没有加入项目时说明找谁，并给出要告诉对方的用户名', async () => {
    openApp('fresh', '#/')
    expect(await screen.findByRole('heading', { level: 1, name: '还没有加入任何项目' })).toBeTruthy()
    expect(screen.getByText('fresh', { selector: 'b' })).toBeTruthy()
  })
})

describe('项目管理员', () => {
  it('多出密钥和项目两页，只看得到自己管的项目的密钥', async () => {
    openApp('mei', '#/keys')
    await screen.findByText('测试', { selector: 'td' })
    expect(await menu()).toEqual(['服务', '体验', '我的密钥', 'API 密钥', '用量', '请求记录', '项目'])
    expect(screen.queryByText('客服系统')).toBeNull()
  })
  it('新建的密钥放在自己管的项目里，不能选别的项目', async () => {
    const user = userEvent.setup()
    openApp('mei', '#/keys')
    await user.click(await screen.findByRole('button', { name: '新建密钥' }))
    const dialog = within(await screen.findByRole('dialog'))
    expect((await dialog.findByRole('combobox', { name: '项目' })).textContent).toContain('speech')
    await user.click(dialog.getByRole('combobox', { name: '项目' }))
    expect((await screen.findAllByRole('option')).map((o) => o.textContent)).toEqual(['speech'])
    await user.keyboard('{Escape}')
    await user.type(dialog.getByLabelText('名称'), '转写')
    await user.click(dialog.getByRole('button', { name: '创建' }))
    await screen.findByText('密钥已创建')
    expect(writes()[0]).toMatchObject({ method: 'POST', path: '/api-keys', body: { name: '转写', project: 'speech' } })
  })
  it('加人、设项目管理员、停用、移出', async () => {
    const user = userEvent.setup()
    openApp('mei', '#/projects/speech')
    expect(within(await item('mei').then(() => document.body)).queryByRole('button', { name: '编辑' })).toBeNull()
    await user.click((await panel('成员')).getByRole('button', { name: '加入成员' }))
    await user.type(await screen.findByLabelText('用户名'), 'viewer')
    await user.click(screen.getByRole('button', { name: '加入' }))
    await item('viewer')
    await rowAction(user, 'viewer', '设为项目管理员')
    expect(await (await item('viewer')).findByText('项目管理员')).toBeTruthy()
    await rowAction(user, 'viewer', '在这个项目里停用')
    await user.click((await confirmBox('在 speech 里停用 viewer？')).getByRole('button', { name: '停用' }))
    expect(await (await item('viewer')).findByText('已停用')).toBeTruthy()
    await rowAction(user, 'viewer', '恢复')
    await waitFor(async () => expect((await item('viewer')).queryByText('已停用')).toBeNull())
    await rowAction(user, 'viewer', '移出项目')
    await user.click((await confirmBox('把 viewer 移出 speech？')).getByRole('button', { name: '移出' }))
    await waitFor(async () => expect((await panel('成员')).queryByText('viewer')).toBeNull())
    expect(writes().map((c) => [c.method, c.path, c.body])).toEqual([
      ['PUT', '/projects/speech/members/viewer', { admin: false }],
      ['PUT', '/projects/speech/members/viewer', { admin: true, disabled: false }],
      ['PUT', '/projects/speech/members/viewer', { admin: true, disabled: true }],
      ['PUT', '/projects/speech/members/viewer', { admin: true, disabled: false }],
      ['DELETE', '/projects/speech/members/viewer', undefined],
    ])
    expect(mock.state.users.find((u) => u.name === 'viewer')?.projects).toEqual(['default'])
  })
  it('不能动自己；用户组带来的人移不出去；别的项目只能看', async () => {
    const user = userEvent.setup()
    openApp('mei', '#/projects/speech')
    await item('mei')
    await user.click(await screen.findByRole('button', { name: 'mei 的操作' }))
    expect((await screen.findAllByRole('menuitem')).filter((m) => m.getAttribute('aria-disabled') !== 'true').map((m) => m.textContent)).toEqual(['单独定额度'])
    await user.keyboard('{Escape}')
    await user.click(await screen.findByRole('button', { name: 'lin 的操作' }))
    const out = await screen.findByRole('menuitem', { name: '移出项目' })
    expect([out.getAttribute('aria-disabled'), out.title]).toEqual(['true', expect.stringContaining('用户组')])
  })
})

describe('管理员', () => {
  it('用量和请求记录写明是谁在体验页里用的，可以按人筛选', async () => {
    const user = userEvent.setup()
    const { unmount } = openApp('admin', '#/usage')
    const keys = await panel('谁用得多')
    expect(await keys.findByText('控制台体验 · zhang')).toBeTruthy()
    expect(row(keys, '客服系统')).toBeTruthy()
    await choose(user, screen.getByLabelText('使用人'), 'lin')
    await waitFor(() => expect(calls.filter((c) => c.path.startsWith('/usage?')).at(-1)?.path).toContain('user=lin'))
    await waitFor(async () => expect((await panel('谁用得多')).queryByText('客服系统')).toBeNull())
    unmount()
    openApp('admin', '#/requests?user=lin')
    await screen.findAllByText('控制台体验 · lin')
    expect(screen.queryByText('知识库')).toBeNull()
  })
  it('角色表里有使用者；没匹配到用户组的人可以是使用者，并加入默认项目', async () => {
    const user = userEvent.setup()
    const { unmount } = openApp('admin', '#/users/roles')
    expect((await screen.findAllByRole('columnheader')).map((h) => h.textContent)).toEqual(['能做什么', '管理员', '运维', '只读', '使用者'])
    unmount()
    openApp('admin', '#/users/identity')
    await choose(user, await screen.findByLabelText('没有匹配任何用户组时'), '允许，角色是使用者')
    const group = within(screen.getByRole('group', { name: '这些人加入哪些项目' }))
    await user.click(await group.findByRole('checkbox', { name: 'default' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(writes().at(-1)?.body).toMatchObject({ identity: { defaultRole: 'user', defaultProjects: ['default'] } }))
  })
  it('服务账号可以当项目管理员', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/users/services')
    await rowAction(user, 'release-pipeline', '编辑')
    const group = within(await screen.findByRole('group', { name: /在哪些项目里当项目管理员/ }))
    await user.click(group.getByRole('checkbox', { name: 'speech' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(writes()[0]?.body).toMatchObject({ projects: ['default', 'speech'], adminProjects: ['speech'] }))
    expect(await screen.findByText('default、speech（项目管理员）')).toBeTruthy()
  })
})
