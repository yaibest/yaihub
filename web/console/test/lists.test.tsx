// SPDX-License-Identifier: Apache-2.0
// 列表分页、搜索、未保存拦截、导航。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { pageSlots } from '../src/ui/table.tsx'
import { choose, confirmBox, openApp, rowAction, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const rows = () => within(screen.getByRole('table')).getAllByRole('row').length - 1
const heading = (name: string | RegExp) => screen.findByRole('heading', { level: 1, name })

it('页码固定 7 个位置，当前页始终在里面', () => {
  expect(pageSlots(1, 5)).toEqual([1, 2, 3, 4, 5])
  expect(pageSlots(2, 20)).toEqual([1, 2, 3, 4, 5, '…', 20])
  expect(pageSlots(9, 20)).toEqual([1, '…', 8, 9, 10, '…', 20])
  expect(pageSlots(19, 20)).toEqual([1, '…', 16, 17, 18, 19, 20])
  for (let page = 1; page <= 20; page++) expect(pageSlots(page, 20)).toHaveLength(7)
})

describe('前端分页的列表', () => {
  beforeEach(() => {
    const one = server.mock.state.users[1]
    if (one) for (let i = 1; i <= 40; i++) server.mock.state.users.push({ ...one, name: `user${String(i).padStart(2, '0')}` })
  })
  it('页码和每页条数写在地址里；改条数停在原来那一段；后退回到上一页', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/users')
    await screen.findByText('zhang')
    expect(rows()).toBe(20)
    await user.click(screen.getByRole('button', { name: '第 3 页' }))
    await waitFor(() => expect(location.hash).toBe('#/users?page=3'))
    await waitFor(() => expect(screen.getByText(/当前第 41–/)).toBeTruthy())
    await choose(user, screen.getByRole('combobox', { name: '每页条数' }), '每页 10 条')
    await waitFor(() => expect(location.hash).toBe('#/users?page=5&size=10'))
    history.back()
    await waitFor(() => expect(location.hash).toBe('#/users?page=3'))
  })
  it('搜索后回到第 1 页，搜索词留在地址里', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/users?page=2')
    await user.type(await screen.findByRole('textbox', { name: /^搜索用户名/ }), 'user40')
    await waitFor(() => expect(rows()).toBe(1))
    expect(location.hash).toBe('#/users?q=user40')
    await user.type(screen.getByRole('textbox', { name: /^搜索用户名/ }), 'x')
    expect(await screen.findByText('没有符合条件的用户')).toBeTruthy()
  })
  it('地址里的页码超出范围时显示最后一页', async () => {
    openApp('admin', '#/users?page=99&size=7')
    await screen.findByText('user40')
    expect(screen.getByRole('button', { name: '第 3 页' }).getAttribute('aria-current')).toBe('page')
  })
})

it('审计日志由服务端分页，总数来自响应头', async () => {
  const user = userEvent.setup()
  const total = server.mock.state.audit.length
  openApp('admin', '#/audit')
  expect(await screen.findByText(new RegExp(`^共 ${total} 条记录，当前第 1–20`))).toBeTruthy()
  expect(server.calls.some((c) => c.path === '/audit-logs?limit=20&offset=0')).toBe(true)
  await user.click(screen.getByRole('button', { name: '下一页' }))
  await waitFor(() => expect(server.calls.some((c) => c.path === '/audit-logs?limit=20&offset=20')).toBe(true))
  expect(await screen.findByText(/当前第 21–40/)).toBeTruthy()
  await user.type(screen.getByLabelText('操作人'), 'zhang')
  await waitFor(() => expect(server.calls.some((c) => c.path === '/audit-logs?actor=zhang&limit=20&offset=0')).toBe(true))
  expect(location.hash).toBe('#/audit')
})

describe('有未保存的修改时离开', () => {
  const edit = async (user: ReturnType<typeof userEvent.setup>) => {
    openApp('admin', '#/settings/platform')
    const input = await screen.findByLabelText('节点失联多久后迁移（秒）')
    await user.clear(input)
    await user.type(input, '999')
    await screen.findByText('有未保存的修改')
  }
  const value = () => screen.getByLabelText<HTMLInputElement>('节点失联多久后迁移（秒）').value
  it('先问一声；留下时内容还在，放弃后才离开', async () => {
    const user = userEvent.setup()
    await edit(user)
    await user.click(screen.getByRole('link', { name: '环境配置' }))
    await user.click((await confirmBox('有未保存的修改')).getByRole('button', { name: '留在这里' }))
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull())
    expect([location.hash, value()]).toEqual(['#/settings/platform', '999'])
    await user.click(screen.getByRole('link', { name: '环境配置' }))
    await user.click((await confirmBox('有未保存的修改')).getByRole('button', { name: '放弃修改并离开' }))
    expect(await screen.findByRole('heading', { name: '模型源' })).toBeTruthy()
    await waitFor(() => expect(location.hash).toBe('#/settings/environment'))
  })
  it('官方配方：能关掉、能改地址、能马上更新；关掉后不能更新', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/settings/platform')
    expect(await screen.findByText(/^现有 158 份/)).toBeTruthy()
    await user.click(screen.getByRole('button', { name: '立即更新' }))
    await waitFor(() => expect(screen.getByText(/^现有 158 份/).textContent).toContain('那次有 3 份新的或改过的'))
    await user.type(screen.getByLabelText('从哪里更新'), 'https://recipes.corp')
    await user.click(screen.getByRole('checkbox', { name: '每天自动更新' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(server.mock.state.settings).toMatchObject({ recipesOff: true, recipesUrl: 'https://recipes.corp' }))
    await waitFor(() => expect(screen.getByRole<HTMLButtonElement>('button', { name: '立即更新' }).disabled).toBe(true))
  })
  it('保存后可以直接离开', async () => {
    const user = userEvent.setup()
    await edit(user)
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(screen.queryByText('有未保存的修改')).toBeNull())
    expect(server.mock.state.settings.migrateAfterSeconds).toBe(999)
    await user.click(await screen.findByRole('link', { name: '凭据' }))
    expect(await screen.findByText('hf-token')).toBeTruthy()
    expect(screen.queryByRole('alertdialog')).toBeNull()
  })
  it('放弃后恢复成已保存的内容', async () => {
    const user = userEvent.setup()
    await edit(user)
    await user.click(screen.getByRole('button', { name: '放弃' }))
    await waitFor(() => expect(value()).toBe('120'))
  })
})

describe('导航', () => {
  it('当前页所在的组自动展开，其他组点开才显示', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/deployments')
    const nav = within(await screen.findByRole('navigation', { name: '主导航' }))
    expect(nav.getByRole('link', { name: '部署' }).getAttribute('aria-current')).toBe('page')
    expect(nav.queryByRole('link', { name: '审计日志' })).toBeNull()
    await user.click(nav.getByRole('button', { name: '系统管理' }))
    await user.click(await nav.findByRole('link', { name: '审计日志' }))
    expect(await heading('审计日志')).toBeTruthy()
  })
  it('没有权限的页面不出现在菜单里', async () => {
    const user = userEvent.setup()
    openApp('viewer', '#/overview')
    await user.click(within(await screen.findByRole('navigation', { name: '主导航' })).getByRole('button', { name: '系统管理' }))
    expect(await screen.findByRole('link', { name: '项目' })).toBeTruthy()
    expect(screen.queryByRole('link', { name: '用户与角色' })).toBeNull()
  })
  it('⌘K 搜索，选中后跳过去', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/overview')
    await heading(/件事/)
    await user.keyboard('{Meta>}k{/Meta}')
    await user.type(await screen.findByPlaceholderText(/^搜索页面/), 'gpu-05')
    await user.click(await screen.findByRole('option', { name: 'gpu-05' }))
    expect(await heading(/gpu-05/)).toBeTruthy()
  })
  it('以前的设置地址还能用', async () => {
    openApp('admin', '#/settings/identity')
    expect(await heading('用户与角色')).toBeTruthy()
    location.hash = '#/settings/channels'
    expect(await screen.findByRole('heading', { name: '推送渠道' })).toBeTruthy()
    expect(location.hash).toBe('#/settings/delivery')
  })
})

it('推送渠道：新增和移除都只改这一项', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/settings/delivery')
  await user.click((await screen.findAllByRole('button', { name: '添加' }))[0] as HTMLElement)
  const save = () => screen.getByRole<HTMLButtonElement>('button', { name: '保存' })
  expect(save().disabled).toBe(true)
  await user.type(screen.getByLabelText('名字'), '工单')
  expect(screen.getByText('已经有这个名字了。')).toBeTruthy()
  await user.type(screen.getByLabelText('名字'), '2')
  await choose(user, screen.getByRole('combobox', { name: '存放机器人地址的凭据' }), 'alert-hook')
  await user.click(save())
  await waitFor(() => expect(server.mock.state.settings.channels?.map((c) => c.name)).toEqual(['值班群', '工单', '工单2']))
  await rowAction(user, '工单2', '移除')
  await user.click((await confirmBox('移除 工单2？')).getByRole('button', { name: '移除' }))
  await waitFor(() => expect(server.mock.state.settings.channels?.map((c) => c.name)).toEqual(['值班群', '工单']))
  expect(server.mock.state.settings.logSinks).toHaveLength(1)
})
