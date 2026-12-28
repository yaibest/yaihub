// SPDX-License-Identifier: Apache-2.0
// 定时加密备份（2-K6）：设置、状态、马上备份一次。
import { fireEvent, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import type { Mock } from '../mock/server.ts'
import { formatPlace, parsePlace, placeProblem } from '../src/lib/backup.ts'
import { objectHref } from '../src/lib/router.ts'
import { choose, fact, openApp, panel, useMockServer, type Call } from './helpers.tsx'

const KEY = 'age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p'
let mock: Mock
let calls: Call[]
beforeEach(() => ({ mock, calls } = useMockServer()))
const type = (label: string | RegExp, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })
const posts = () => calls.filter((c) => c.method === 'POST' && c.path === '/backup')

describe('存放位置', () => {
  it('对象存储：拆开再合起来还是原样', () => {
    const text = 's3://yaihub-backup/prod/a%20b?endpoint=https%3A%2F%2Fminio.corp%3A9000&region=cn-east'
    const place = parsePlace(text)
    expect(place).toEqual({ kind: 's3', dir: '', endpoint: 'https://minio.corp:9000', bucket: 'yaihub-backup', prefix: 'prod/a b', region: 'cn-east' })
    expect(formatPlace(place)).toBe(text)
    expect(formatPlace({ ...place, prefix: '/备份?#/', endpoint: '', region: '' })).toBe('s3://yaihub-backup/%E5%A4%87%E4%BB%BD%3F%23')
    expect(parsePlace('s3://b').bucket).toBe('b')
    expect(formatPlace(parsePlace('s3://b'))).toBe('s3://b')
  })
  it('目录和默认', () => {
    expect(formatPlace(parsePlace(undefined))).toBe('')
    expect(formatPlace(parsePlace('/backup'))).toBe('/backup')
    expect(placeProblem(parsePlace('backup'))).toMatch(/以 \/ 开头/)
    expect(placeProblem(parsePlace('/backup'))).toBeUndefined()
    expect(placeProblem(parsePlace('s3://'))).toMatch(/存储桶/)
    expect(placeProblem({ ...parsePlace('s3://backup'), endpoint: 'minio:9000' })).toMatch(/https:\/\//)
    expect(placeProblem({ ...parsePlace('s3://backup'), endpoint: 'http://minio:9000' })).toBeUndefined()
  })
  it('事件里的备份能点过来', () => expect(objectHref('backup')).toBe('#/settings/backup'))
})

it('从零打开：没填公钥存不了，私钥不让填进来', async () => {
  mock.state.settings = { version: 1, env: {} }
  mock.state.backup = { running: false }
  const user = userEvent.setup()
  openApp('admin', '#/settings/backup')
  const status = await panel('最近的备份')
  expect(await status.findByText('还没有备份过')).toBeTruthy()
  expect(fact(status, '下一次')).toBe('没有打开定时备份')
  expect(status.getByRole('button', { name: '马上备份一次' })).toHaveProperty('disabled', true)
  expect(screen.getByText(/机器坏了备份也就没了/)).toBeTruthy()

  await user.click(screen.getByRole('checkbox', { name: '每天自动备份' }))
  expect(screen.getByText('备份里有主密钥，必须加密：要填公钥。')).toBeTruthy()
  type('公钥', 'AGE-SECRET-KEY-1ABC')
  expect(screen.getByText(/是私钥，不要填到平台里/)).toBeTruthy()
  type('公钥', ` ${KEY}\n`)
  type('每天几点', '02:30')
  await user.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(mock.state.settings.backup).toEqual({ at: '02:30', keep: 7, publicKey: KEY }))
})

it('存到对象存储：密钥成对填，别的设置原样带上', async () => {
  mock.state.settings = { ...mock.state.settings, backup: { at: '03:00', publicKey: KEY } }
  const user = userEvent.setup()
  openApp('admin', '#/settings/backup')
  expect(await screen.findByLabelText('保留最近几份')).toHaveProperty('value', '0')
  await user.click(screen.getByRole('button', { name: '对象存储' }))
  expect(screen.getByText(/要填存储桶的名字/)).toBeTruthy()
  type('地址', 'https://minio.corp:9000')
  type('存储桶', 'backup')
  type('访问密钥（Access Key）', 'ak')
  expect(screen.getByText('访问密钥和私有密钥要一起填。')).toBeTruthy()
  await choose(user, screen.getByRole('combobox', { name: '私有密钥的凭据' }), 'backup-s3')
  type('保留最近几份', '14')
  const { channels } = mock.state.settings
  await user.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(mock.state.settings.backup).toEqual({ at: '03:00', keep: 14, publicKey: KEY, location: 's3://backup?endpoint=https%3A%2F%2Fminio.corp%3A9000', accessKey: 'ak', accessSecret: 'backup-s3' }))
  expect(mock.state.settings.channels).toEqual(channels)
})

it('关掉以后，别的都还留着', async () => {
  const before = mock.state.settings.backup
  const user = userEvent.setup()
  openApp('admin', '#/settings/backup')
  await user.click(await screen.findByRole('checkbox', { name: '每天自动备份' }))
  await user.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(mock.state.settings.backup?.at).toBeUndefined())
  expect({ ...mock.state.settings.backup, at: '03:00' }).toEqual(before)
})

it('看得到上次成功和失败的原因；马上备份一次', async () => {
  mock.state.backup = { ...mock.state.backup, error: '对象存储返回 403：AccessDenied', errorAt: new Date(Date.now() - 630_000).toISOString(), note: '有 1 份旧备份没删掉' }
  const user = userEvent.setup()
  openApp('admin', '#/settings/backup')
  const status = await panel('最近的备份')
  expect(await status.findByText('最近一次失败了')).toBeTruthy()
  expect(fact(status, '上次成功')).toBe('9 小时前')
  expect(fact(status, '大小')).toBe('48.3 MB，用了 6 秒')
  expect(status.getByText(/AccessDenied/).textContent).toContain('10 分钟前失败')
  expect(status.getByText('有 1 份旧备份没删掉')).toBeTruthy()
  const run = status.getByRole('button', { name: '马上备份一次' })
  type('保留最近几份', '3')
  expect(run).toHaveProperty('disabled', true)
  type('保留最近几份', '7')
  await user.click(run)
  expect(await status.findByText('正在备份')).toBeTruthy()
  expect(posts()).toHaveLength(1)
  expect(run).toHaveProperty('disabled', true)
})

it('不是管理员：能看状态，不能改也不能备份', async () => {
  openApp('zhang', '#/settings/backup')
  const status = await panel('最近的备份')
  expect(await status.findByText('正常')).toBeTruthy()
  expect(status.getByRole('button', { name: '马上备份一次' })).toHaveProperty('disabled', true)
  expect(screen.getByLabelText('公钥')).toHaveProperty('disabled', true)
})
