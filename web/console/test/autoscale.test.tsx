// SPDX-License-Identifier: Apache-2.0
// 自动扩缩（2-M4）：打开、改上下限和时间表、关掉；看得出现在怎么样、最近为什么加减。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { choose, openApp, useMockServer, type Call } from './helpers.tsx'
import type { Mock } from '../mock/server.ts'
import { autoscaleForm, autoscaleInput, autoscaleProblem, scheduleText } from '../src/lib/autoscale.ts'
import { toYaml } from '../src/pages/Deployment.tsx'

let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const deployment = (name: string) => mock.state.deployments.find((d) => d.name === name)
const button = (name: string) => screen.getByRole('button', { name })
const last = (method: string, path: string) => calls.findLast((c) => c.method === method && c.path === path)?.body as Record<string, unknown> | undefined
const dialog = async (name: string) => within(await screen.findByRole('dialog', { name }))

it('副本数旁边标着自动，点开看现在的负载、时间表、最近的加减和原因', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/deployments')
  const row = within((await screen.findByRole('link', { name: 'qwen3-asr-1.7b' })).closest('tr') as HTMLElement)
  expect(row.getByText('自动，1–4')).toBeTruthy()
  location.hash = '#/deployments/qwen3-asr-1.7b'
  await user.click(await screen.findByRole('button', { name: '自动，1–4' }))
  const box = await dialog('自动扩缩 qwen3-asr-1.7b')
  expect(box.getByText('13.4')).toBeTruthy()
  expect(box.getByText(/平均每个副本处理 11.2 个请求：设定的值的 70%。新副本要约 3 分钟才能用/)).toBeTruthy()
  expect(box.getByText('周一到周五 08:00 起最少 2 个')).toBeTruthy()
  expect(box.getByText(/^下一次：.*最少 2 个/)).toBeTruthy()
  expect(await box.findByText('正在处理 21 个，每个副本 11.2 个，由 1 个加到 2 个')).toBeTruthy()
  expect(box.getByText('最近 15 分钟最多正在处理 7 个，每个副本 11.2 个，由 2 个减到 1 个')).toBeTruthy()
  await user.click(box.getByRole('button', { name: '修改' }))
  expect((await dialog('扩缩 qwen3-asr-1.7b')).getByLabelText('最多几个副本')).toBeTruthy()
})

it('没加上、暂停、有网关断开时，写明原因', async () => {
  Object.assign(deployment('qwen3-asr-1.7b')?.autoscaling ?? {}, { short: '还差 1 个副本：没有空闲的加速卡', paused: '正在滚动更新，暂停增减', note: '有网关断开，暂时不减' })
  const user = userEvent.setup()
  openApp('admin', '#/deployments/qwen3-asr-1.7b')
  await user.click(await screen.findByRole('button', { name: '自动，1–4' }))
  const box = await dialog('自动扩缩 qwen3-asr-1.7b')
  for (const text of ['还差 1 个副本：没有空闲的加速卡', '正在滚动更新，暂停增减', '有网关断开，暂时不减']) expect(box.getByText(text)).toBeTruthy()
})

it('从固定个数换成自动：填好了才能保存，不带 replicas；再关掉', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/deployments/qwen4-35b-a3b')
  await user.click(await screen.findByRole('button', { name: '扩缩' }))
  let box = await dialog('扩缩 qwen4-35b-a3b')
  await user.click(box.getByRole('button', { name: '自动' }))
  const save = () => box.getByRole('button', { name: '保存' }) as HTMLButtonElement
  expect(box.getByText('填写最多几个副本。')).toBeTruthy()
  expect(save().disabled).toBe(true)
  expect((box.getByLabelText('每个副本适合同时处理几个请求') as HTMLInputElement).placeholder).toBe('48') // 过载保护的上限
  expect(box.getByText('平均每个副本超过 33.6 个请求就加。')).toBeTruthy()
  await user.type(box.getByLabelText('最多几个副本'), '6')
  await user.click(box.getByRole('button', { name: '加一条' }))
  const line = within(box.getByRole('group', { name: '时间表第 1 条' }))
  await user.clear(line.getByLabelText('最少几个'))
  await user.type(line.getByLabelText('最少几个'), '9')
  expect(box.getByText('时间表第 1 条：最少几个，要在 2 和 6 之间。')).toBeTruthy()
  await user.clear(line.getByLabelText('最少几个'))
  await user.type(line.getByLabelText('最少几个'), '4')
  await user.click(save())
  await waitFor(() => expect(last('PUT', '/deployments/qwen4-35b-a3b')?.autoscale).toEqual({ min: 2, max: 6, target: 0.7, schedules: [{ cron: '0 8 * * 1-5', min: 4 }] }))
  expect(last('PUT', '/deployments/qwen4-35b-a3b')).not.toHaveProperty('replicas')
  expect(deployment('qwen4-35b-a3b')?.revision).toBe(3)
  const now = deployment('qwen4-35b-a3b')
  expect(now && toYaml(now)).toMatch(/autoscale:\n {2}min: 2\n {2}max: 6/)
  expect(await screen.findByRole('button', { name: '自动，2–6' })).toBeTruthy()

  await user.click(button('扩缩'))
  box = await dialog('扩缩 qwen4-35b-a3b')
  await user.click(box.getByRole('button', { name: '固定个数' }))
  await user.click(save())
  await waitFor(() => expect(last('PUT', '/deployments/qwen4-35b-a3b')).toMatchObject({ autoscale: { max: 0 }, replicas: 2 }))
  await waitFor(() => expect(screen.queryByRole('button', { name: '自动，2–6' })).toBeNull())
})

it('接近上限时，自动的部署提示调整上限', async () => {
  Object.assign(deployment('qwen4-35b-a3b') ?? {}, { autoscale: { min: 1, max: 2 } })
  openApp('zhang', '#/deployments/qwen4-35b-a3b')
  expect(await screen.findByRole('button', { name: '调整上限' })).toBeTruthy()
  expect(screen.queryByRole('button', { name: '增加副本' })).toBeNull()
})

it('编辑部署时也能改；改别的不会丢掉自动扩缩', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/deploy-edit/qwen3-asr-1.7b')
  expect((await screen.findByLabelText('最多几个副本') as HTMLInputElement).value).toBe('4')
  expect(screen.queryByLabelText('副本数')).toBeNull()
  const second = within(screen.getByRole('group', { name: '时间表第 2 条' }))
  expect((second.getByLabelText('几点') as HTMLInputElement).value).toBe('20:00')
  await choose(user, second.getByLabelText('哪几天'), '周六和周日')
  await user.click(button('保存并更新'))
  await waitFor(() => expect(last('PUT', '/deployments/qwen3-asr-1.7b')?.autoscale).toEqual({ min: 1, max: 4, perReplica: 16, target: 0.7, schedules: [{ cron: '0 8 * * 1-5', min: 2 }, { cron: '0 20 * * 0,6', min: 1 }] }))
  expect(last('PUT', '/deployments/qwen3-asr-1.7b')).not.toHaveProperty('replicas')
})

it('使用者以外的人才能改：查看者只能看', async () => {
  const user = userEvent.setup()
  openApp('viewer', '#/deployments/qwen3-asr-1.7b')
  await user.click(await screen.findByRole('button', { name: '自动，1–4' }))
  expect(((await dialog('自动扩缩 qwen3-asr-1.7b')).getByRole('button', { name: '修改' }) as HTMLButtonElement).disabled).toBe(true)
})

describe('表单和接口之间的转换', () => {
  const a = { min: 1, max: 6, perReplica: 32, target: 0.65, schedules: [{ cron: '30 8 * * 1-5', min: 4 }, { cron: '0 20 * * *', min: 1 }, { cron: '0 0 1 * *', min: 2 }, { cron: '*/5 * * * *', min: 2 }] }
  it('来回转换不变', () => {
    expect(autoscaleInput(autoscaleForm(a))).toEqual(a)
    expect(autoscaleForm(a).schedules.map((s) => s.when)).toEqual(['workdays', 'daily', 'cron', 'cron'])
    expect(a.schedules.map(scheduleText)).toEqual(['周一到周五 08:30 起最少 4 个', '每天 20:00 起最少 1 个', '0 0 1 * * 起最少 2 个', '*/5 * * * * 起最少 2 个'])
    expect(autoscaleForm(undefined).on).toBe(false)
    expect(autoscaleForm({ min: 0, max: 0 }).on).toBe(false)
  })
  it('说明还差什么', () => {
    const f = autoscaleForm(a)
    expect(autoscaleProblem(f)).toBeUndefined()
    expect(autoscaleProblem({ ...f, on: false, max: '' })).toBeUndefined()
    expect(autoscaleProblem({ ...f, min: '0' })).toMatch('最少要有 1 个')
    expect(autoscaleProblem({ ...f, max: '0' })).toMatch('最多几个')
    expect(autoscaleProblem({ ...f, min: '7' })).toMatch('不能小于')
    expect(autoscaleProblem({ ...f, perReplica: '0' })).toMatch('1 以上')
    expect(autoscaleProblem({ ...f, target: '120' })).toMatch('100%')
    expect(autoscaleProblem({ ...f, schedules: [{ when: 'daily', time: '', cron: '', min: '1' }] })).toMatch('填写时间')
    expect(autoscaleProblem({ ...f, schedules: [{ when: 'cron', time: '', cron: '0 8 * *', min: '1' }] })).toMatch('五段')
  })
})
