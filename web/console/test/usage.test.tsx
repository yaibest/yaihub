// SPDX-License-Identifier: Apache-2.0
// 用量页（2-L4）：换着角度看谁用得多；最终用户；缓存命中和推理；密钥上的开关。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { choose, openApp, panel, row, rowAction, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const last = (step: string) => new URLSearchParams(calls.filter((c) => c.path.startsWith('/usage?') && c.path.includes(`step=${step}`)).at(-1)?.path.split('?')[1])
const views = async () => within(await screen.findByRole('group', { name: '按什么看' }))
const heads = () => screen.getAllByRole('columnheader').map((h) => h.textContent)

describe('谁用得多', () => {
  it('默认按密钥，用得多的在前面，带上缓存命中和推理', async () => {
    openApp('admin', '#/usage')
    const box = await panel('谁用得多')
    expect(await box.findByText('知识库')).toBeTruthy()
    expect(heads()).toEqual(['密钥', '请求', 'token 占比', '输入 token', '缓存命中', '输出 token', '其中推理', '图片', '成本（元）', '错误', '被拒绝'])
    expect(box.getAllByRole('row')[1]?.textContent).toContain('知识库')
    expect(row(box, '客服系统')[4]).toMatch(/^\d+%$/)
    // 上面的总数也写
    expect(screen.getByText(/^缓存命中 \d+%$/)).toBeTruthy()
    expect(screen.getByText(/^推理占 \d+%$/)).toBeTruthy()
  })
  it('换着看：服务、项目、使用人、部署；只查需要的那一份', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/usage')
    const box = await panel('谁用得多')
    expect((await views()).getAllByRole('button').map((b) => b.textContent)).toEqual(['密钥', '服务', '项目', '使用人', '部署', '最终用户'])
    for (const [name, group, seen] of [['服务', 'service', 'asr'], ['项目', 'project', 'speech'], ['使用人', 'user', '应用密钥，不算在个人头上'], ['部署', 'target', 'qwen3-asr-1.7b']] as const) {
      await user.click((await views()).getByRole('button', { name }))
      expect(await box.findByText(seen, { selector: 'td' })).toBeTruthy()
      expect(last('total').get('groupBy')).toBe(group)
    }
    expect(last('hour').get('groupBy')).toBe('service')
    // 已经只看一个项目了，就不用再按项目分
    await choose(user, screen.getByLabelText('项目'), 'speech')
    await waitFor(async () => expect((await views()).queryByRole('button', { name: '项目' })).toBeNull())
  })
  it('使用者不能按人和部署看', async () => {
    openApp('lin', '#/usage')
    expect((await views()).getAllByRole('button').map((b) => b.textContent)).toEqual(['密钥', '服务', '项目'])
  })
  it('导出的比表里细，部署也带上', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:x', revokeObjectURL: () => undefined }))
    openApp('admin', '#/usage')
    await user.click((await views()).getByRole('button', { name: '部署' }))
    await user.click(screen.getByRole('button', { name: '导出 CSV' }))
    await waitFor(() => expect(last('hour').get('format')).toBe('csv'))
    expect(last('hour').get('groupBy')).toBe('key,service,project,target')
  })
})

describe('最终用户', () => {
  it('只列前 100 个，写明一共多少个和从哪天算起；能查一个', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/usage')
    await user.click((await views()).getByRole('button', { name: '最终用户' }))
    const box = await panel('谁用得多')
    expect(await box.findByText('请求里没有写')).toBeTruthy()
    expect(box.getAllByRole('row').length).toBe(101)
    expect(box.getByText(/^最终用户按天记，这里从 .+ 零点算起。一共 131 个，只列用得最多的 100 个。/)).toBeTruthy()
    expect(heads()).not.toContain('token 占比')
    await user.type(box.getByLabelText('查一个最终用户'), '工号 10300')
    await waitFor(() => expect(box.getAllByRole('row').length).toBe(2))
    expect(row(box, '工号 10300')[0]).toBe('工号 10300')
    await user.type(box.getByLabelText('查一个最终用户'), '9')
    expect(await box.findByText('这段时间没有这个最终用户的请求')).toBeTruthy()
  })
  it('没有打开统计时，说明去哪里打开', async () => {
    const user = userEvent.setup()
    for (const k of mock.state.keys) k.endUsers = 'off'
    openApp('admin', '#/usage')
    await user.click((await views()).getByRole('button', { name: '最终用户' }))
    expect(within(await screen.findByText(/^还没有记录/)).getByRole('link', { name: 'API 密钥' })).toBeTruthy()
  })
  it('在密钥上打开；改成只记哈希时说明以前的还在', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/keys')
    await rowAction(user, '客服系统', '编辑')
    const dialog = within(await screen.findByRole('dialog'))
    const field = dialog.getByRole('combobox', { name: '统计最终用户' })
    expect(field.textContent).toContain('原样记下')
    expect(dialog.getByText(/手机号、邮箱时，请选“只记哈希”/)).toBeTruthy()
    await choose(user, field, '统计，只记哈希')
    expect(dialog.getByText(/以前原样记下的还在，满 90 天才删/)).toBeTruthy()
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(mock.state.keys.find((k) => k.name === '客服系统')?.endUsers).toBe('hash'))
  })
})
