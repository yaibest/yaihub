// SPDX-License-Identifier: Apache-2.0
// 第 2 阶段的页面：项目、资源池、企业账号登录、推送与外送、音色、压测、容量、分批升级、多机通信测试、请求记录。
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { readdirSync, readFileSync } from 'node:fs'
import { beforeEach, describe, expect, it } from 'vitest'
import { App } from '../src/App.tsx'
import { getToken } from '../src/api/session.ts'
import type { RequestLog } from '../src/api/types.ts'
import { reason } from '../src/lib/requests.ts'
import { choose, confirmBox, openApp, rowAction, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const button = (name: string | RegExp) => screen.getByRole('button', { name })
const click = async (name: string | RegExp) => userEvent.setup().click(await screen.findByRole('button', { name }))
const dialog = async () => within(await screen.findByRole('dialog'))
const writes = () => server.calls.filter((c) => c.method !== 'GET')
const fill = async (label: string | RegExp, text: string) => {
  const user = userEvent.setup()
  const input = await screen.findByLabelText(label)
  await user.clear(input)
  await user.type(input, text)
}

describe('单点登录', () => {
  it('登录页有企业账号入口，本地登录照常显示', async () => {
    render(<App />)
    const link = await screen.findByRole('link', { name: '用公司账号登录' })
    expect(link.getAttribute('href')).toBe('/api/v1/auth/oidc/login')
    expect(screen.getByLabelText('密码')).toBeTruthy()
  })
  it('回来后用一次性代码换令牌，代码不留在地址里', async () => {
    location.hash = '#/login?code=mock-code'
    render(<App />)
    await waitFor(() => expect(getToken()).toBe('mock-zhang'))
    expect(location.hash).not.toContain('code')
    expect(writes().map((c) => [c.path, c.body])).toEqual([['/auth/oidc/exchange', { code: 'mock-code' }]])
  })
  it('失败时说明原因', async () => {
    location.hash = `#/login?error=${encodeURIComponent('你不在允许登录的用户组里')}`
    render(<App />)
    expect((await screen.findByRole('alert')).textContent).toContain('你不在允许登录的用户组里')
    expect(getToken()).toBeNull()
  })
  it('企业账号不能在这里改密码', async () => {
    openApp('wang', '#/overview')
    await screen.findByRole('navigation')
    expect(screen.queryByRole('button', { name: '修改密码' })).toBeNull()
  })
})

describe('项目', () => {
  it('显示配额占用，新建时提交配额、资源池、限额和成员', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/projects')
    expect((await screen.findAllByText(/\d+ \/ 5/)).length).toBeGreaterThan(0)
    await click('新建项目')
    await fill('名字', 'vision')
    await fill(/^卡数配额/, '8')
    await user.click(screen.getByRole('checkbox', { name: '只能使用指定的资源池' }))
    expect(button('创建')).toHaveProperty('disabled', true)
    await user.click(screen.getByRole('checkbox', { name: /^prod/ }))
    await user.click(screen.getByRole('checkbox', { name: /^zhang/ }))
    await fill(/每分钟图片/, '60')
    await click('创建')
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(writes()[0]).toMatchObject({ path: '/projects', body: { name: 'vision', deviceQuota: 8, limits: { ipm: 60 }, pools: ['prod'], members: ['zhang'] } })
  })
  it('管理员可以把对象移进来', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/projects/speech')
    await click('移入对象')
    await user.click((await screen.findAllByRole('checkbox', { name: /^glm-5\.3-flash/ }))[0] as HTMLElement)
    await click('移入')
    await waitFor(() => expect(writes()[0]).toMatchObject({ path: '/projects/speech/move', body: { deployments: ['glm-5.3-flash'] } }))
  })
  it('只有一个项目的成员看不到筛选框', async () => {
    openApp('viewer', '#/deployments')
    await screen.findByRole('heading', { name: '部署' })
    await screen.findByRole('link', { name: 'qwen4-35b-a3b' })
    expect(screen.queryByRole('combobox', { name: '项目' })).toBeNull()
  })
  it('有多个项目时可以按项目筛选', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/deployments')
    await choose(user, await screen.findByRole('combobox', { name: '项目' }), 'speech')
    expect(await screen.findByRole('link', { name: 'qwen3-asr-1.7b' })).toBeTruthy()
    expect(screen.queryByRole('link', { name: 'qwen4-35b-a3b' })).toBeNull()
    await choose(user, screen.getByRole('combobox', { name: '项目' }), '全部项目')
    expect(await screen.findByRole('link', { name: 'qwen4-35b-a3b' })).toBeTruthy()
  })
})

it('资源池：显示节点和网关，默认池不能删除', async () => {
  openApp('admin', '#/pools/prod')
  expect(await screen.findByText(/gw-prod-1/)).toBeTruthy()
  expect(screen.getByRole<HTMLButtonElement>('button', { name: '删除' }).disabled).toBe(true)
})

describe('设置', () => {
  it('推送渠道：改完要先保存才能测试', async () => {
    openApp('admin', '#/settings/delivery')
    expect(await screen.findByText(/HTTP 500/)).toBeTruthy()
    const user = userEvent.setup()
    await rowAction(user, '值班群', '编辑和测试')
    const test = () => screen.findByRole<HTMLButtonElement>('button', { name: '发一条测试消息' })
    expect((await test()).disabled).toBe(false)
    await user.click(await test())
    await waitFor(() => expect(writes()[0]).toMatchObject({ path: '/settings/test', body: { target: 'channel', name: '值班群' } }))
    await user.type(screen.getByLabelText('名字'), '2')
    expect((await test()).disabled).toBe(true)
    await click('保存')
    await waitFor(() => expect(writes()[1]).toMatchObject({ method: 'PUT', path: '/settings', body: { channels: [{ name: '值班群2', type: 'wecom', urlSecret: 'alert-hook' }, { name: '工单' }] } }))
  })
  it('日志外送：保存时不丢别的设置', async () => {
    openApp('admin', '#/settings/delivery')
    await rowAction(userEvent.setup(), '公司日志', '编辑和测试')
    await fill('租户（可选）', 'team-a')
    await click('保存')
    await waitFor(() => expect(writes()[0]?.body).toMatchObject({ logSinks: [{ name: '公司日志', tenant: 'team-a' }], channels: [{ name: '值班群' }, { name: '工单' }], identity: { defaultRole: '' } }))
  })
  it('日志外送：UDP 说明会丢', async () => {
    openApp('admin', '#/settings/delivery')
    const add = (await screen.findAllByRole('button', { name: '添加' })).pop()
    if (!add) throw new Error('没有“添加”')
    await userEvent.click(add)
    await choose(userEvent.setup(), await screen.findByRole('combobox', { name: '类型' }), 'syslog')
    await fill('地址', 'tcp://syslog.corp:601')
    expect(screen.getByText(/没有加密/).textContent).not.toMatch(/UDP/)
    await fill('地址', 'udp://syslog.corp:514')
    expect(screen.getByText(/没有加密/).textContent).toMatch(/UDP 也没有应答，对方忙的时候会丢/)
  })
  it('登录方式：保存用户组映射', async () => {
    openApp('admin', '#/users/identity')
    await fill('用户组', 'voice-team')
    await click('保存')
    await waitFor(() => expect(writes()[0]?.body).toMatchObject({ identity: { oidc: { issuer: 'https://sso.corp/realms/main' }, groupRules: [{ group: 'voice-team', role: 'operator', projects: ['default', 'speech'] }] } }))
  })
})

it('密钥：限额可以改，不填就不限', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/keys')
  await rowAction(user, '客服系统', '编辑')
  await fill(/每分钟请求/, '100')
  await fill(/每分钟图片/, '30')
  await click('保存')
  await waitFor(() => expect(writes()[0]).toMatchObject({ method: 'PUT', body: { rpm: 100, tpm: 2_000_000, ipm: 30, maxSessions: 100 } }))
})

it('请求记录：按编号查得到由谁处理、卡在哪一步', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/requests')
  expect(await screen.findByText(/还有 4,120 个失败的、0 个慢的请求超过了每分钟的上限/)).toBeTruthy()
  expect((await screen.findAllByText('慢在“等引擎返回”')).length).toBeGreaterThan(0)
  await user.click(screen.getByRole('button', { name: '失败' }))
  await waitFor(() => expect(screen.queryByText('慢在“等引擎返回”')).toBeNull())
  expect(server.calls.at(-1)?.path).toMatch(/kind=failed/)
  expect(screen.getAllByText('密钥不对').length).toBeGreaterThan(0)
  await user.type(screen.getByRole('textbox', { name: '按请求编号查' }), 'order-7')
  const waited = await screen.findByText('最慢的一步')
  expect(waited.closest('tr')?.textContent).toMatch(/等引擎返回.*7.8 秒/)
  expect(screen.getByRole('link', { name: 'qwen4-35b-a3b' }).parentElement?.textContent).toBe('qwen4-35b-a3b 副本 #2')
  expect(screen.getByText(/引擎忙不过来/)).toBeTruthy()
  expect(location.hash).toBe('#/requests?kind=failed&q=order-7')
  await user.clear(screen.getByRole('textbox', { name: '按请求编号查' }))
  await user.type(await screen.findByRole('textbox', { name: '按请求编号查' }), 'nope')
  expect(await screen.findByText(/没有找到 nope/)).toBeTruthy()
})

it('请求记录：网关的每个错误代码都有说明', () => {
  const dir = '../../internal/gateway'
  const source = readdirSync(dir).filter((f) => f.endsWith('.go') && !f.endsWith('_test.go')).map((f) => readFileSync(`${dir}/${f}`, 'utf8')).join('\n')
  const codes = new Set([...source.matchAll(/(?:code: |unavailable\(|unauthorized\(|code[A-Z]\w+ += |take\.\w+, )"([a-z_]+)"/g)].map((m) => m[1] ?? ''))
  expect(codes.size).toBeGreaterThan(25)
  expect([...codes].filter((code) => reason({ code } as RequestLog) === code)).toEqual([])
})

it('图片生成：用量里有张数，容量页说明不能压测，压测里选不到', async () => {
  const user = userEvent.setup()
  const { unmount } = openApp('admin', '#/usage')
  expect((await screen.findAllByText('生成图片')).length).toBeGreaterThan(1)
  expect(await screen.findByRole('columnheader', { name: '图片' })).toBeTruthy()
  unmount()
  const next = openApp('admin', '#/deployments/flux.2-klein-4b/capacity')
  expect(await screen.findByText(/图片生成还不能压测/)).toBeTruthy()
  next.unmount()
  openApp('admin', '#/bench')
  await click('新建压测')
  await user.click(await screen.findByRole('combobox', { name: /部署/ }))
  expect(await screen.findByRole('option', { name: /qwen3-tts/ })).toBeTruthy()
  expect(screen.queryByRole('option', { name: /flux/ })).toBeNull()
})

it('服务：可以分流到 LoRA，并按引擎负载选副本', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/services')
  await rowAction(user, 'chat-default', '调整分流')
  await user.click(await screen.findByLabelText(/finance/))
  fireEvent.change(screen.getByRole('slider', { name: /finance/ }), { target: { value: '10' } })
  await choose(user, screen.getByRole('combobox', { name: '负载均衡' }), '最低负载')
  await click(/保存/)
  await waitFor(() => expect(writes()).toHaveLength(1))
  const body = writes()[0]?.body as { spec: { targets: unknown[]; routing: string } }
  expect(body.spec.routing).toBe('least_load')
  expect(body.spec.targets).toContainEqual(expect.objectContaining({ adapter: 'finance' }))
})

it('服务：按前缀选副本，并看得到缓存命中率', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/services')
  expect(await screen.findByText('负载均衡：按前缀，缓存命中 74%')).toBeTruthy()
  await rowAction(user, 'embed', '调整分流')
  await choose(user, await screen.findByRole('combobox', { name: '负载均衡' }), '按前缀')
  expect(screen.getByText(/开头相同的请求去同一个副本/)).toBeTruthy()
  await click(/保存/)
  await waitFor(() => expect(writes()).toHaveLength(1))
  expect((writes()[0]?.body as { spec: { routing: string } }).spec.routing).toBe('prefix')
  expect(await screen.findByText('负载均衡：按前缀，最近 1 小时没有缓存命中的记录')).toBeTruthy()
})

describe('部署', () => {
  it('温备副本和运行中的副本分开显示', async () => {
    openApp('admin', '#/deployments/qwen3-asr-1.7b')
    expect((await screen.findAllByText('温备')).length).toBeGreaterThan(0)
  })
  it('容量页给出余量和需要的副本数', async () => {
    openApp('admin', '#/deployments/qwen4-35b-a3b/capacity')
    expect(await screen.findByText(/需要 3 个副本/)).toBeTruthy()
    await fill(/^目标负载/, '100000')
    await waitFor(() => expect(server.calls.some((c) => c.path.includes('capacity') && c.path.includes('target=100000'))).toBe(true))
  })
  it('没有压测过时给出开始压测的入口', async () => {
    openApp('admin', '#/deployments/glm-5.3-flash/capacity')
    expect((await screen.findAllByText(/还没有压测过/)).length).toBeGreaterThan(0)
    expect(screen.getAllByRole('link', { name: /开始压测/ }).length).toBeGreaterThan(0)
  })
  it('按建议重试时保留优先级和温备', async () => {
    const d = server.mock.state.deployments.find((x) => x.name === 'glm-5.3-flash')
    Object.assign(d ?? {}, { priority: 20, warmStandby: 1 })
    openApp('admin', '#/deployments/glm-5.3-flash')
    await click('把上下文降到 65536 并重试')
    await waitFor(() => expect(writes()[0]?.body).toMatchObject({ priority: 20, warmStandby: 1 }))
  })
})

describe('音色', () => {
  it('没有授权说明不能上传；上传时发出表单', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/voices')
    await click('上传音色')
    await fill('名字', 'lili')
    await user.upload(screen.getByLabelText(/^参考音频/), new File(['RIFF'], 'a.wav', { type: 'audio/wav' }))
    expect(button('上传')).toHaveProperty('disabled', true)
    await fill(/^授权说明/, '李丽，2026-12-20 同意')
    await user.click(button('上传'))
    await waitFor(() => expect(writes()).toHaveLength(1))
    const form = writes()[0]?.body as FormData
    expect([form.get('name'), form.get('consent'), form.get('audio') instanceof File]).toEqual(['lili', '李丽，2026-12-20 同意', true])
  })
})

describe('压测', () => {
  it('报告显示安全容量、瓶颈和对比', async () => {
    openApp('admin', '#/bench/b2')
    expect((await screen.findAllByText(/显存（KV 缓存）/)).length).toBeGreaterThan(0)
    expect(screen.getByText(/-7\.1/)).toBeTruthy()
  })
  it('回归压测带上这次的编号', async () => {
    openApp('admin', '#/bench/b2')
    await click('回归压测')
    await userEvent.setup().click((await dialog()).getByRole('button', { name: /开始/ }))
    await waitFor(() => expect(writes()[0]).toMatchObject({ path: '/benchmarks', body: { baseline: 'b2' } }))
  })
  it('压线上服务要先确认', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/bench')
    await click('新建压测')
    await user.click((await dialog()).getByRole('button', { name: '整个服务' }))
    await choose(user, (await dialog()).getByRole('combobox', { name: '服务' }), /^qwen4（/)
    await user.click(button('开始压测'))
    expect(await screen.findByText(/抢资源，线上的延迟会变高/)).toBeTruthy()
    await user.click((await confirmBox('会影响线上服务')).getByRole('button', { name: '仍然压测' }))
    await waitFor(() => expect(writes()).toHaveLength(2))
    expect(writes()[1]?.body).toMatchObject({ service: 'qwen4', confirm: true })
  })
})

describe('节点', () => {
  it('分批升级：第一批升级后等人确认才继续', async () => {
    openApp('admin', '#/nodes')
    await click('一切正常，继续升级')
    await waitFor(() => expect(writes()[0]).toMatchObject({ path: '/node-upgrades/u1/actions', body: { action: 'continue' } }))
  })
  it('分批升级只有管理员能操作', async () => {
    openApp('zhang', '#/nodes')
    expect((await screen.findByRole<HTMLButtonElement>('button', { name: '一切正常，继续升级' })).disabled).toBe(true)
  })
  it('有副本时不能测试多机通信；空闲时选另一台再开始', async () => {
    const user = userEvent.setup()
    for (const n of server.mock.state.nodes.slice(0, 2)) {
      n.state = 'maintenance'
      for (const d of n.devices) Object.assign(d, { deployment: undefined, replica: undefined })
    }
    const view = openApp('admin', '#/nodes/gpu-03/checks')
    expect((await screen.findByRole<HTMLButtonElement>('button', { name: '多机通信测试' })).disabled).toBe(true)
    view.unmount()
    openApp('admin', '#/nodes/gpu-01/checks')
    await click('多机通信测试')
    await user.click(await screen.findByRole('checkbox', { name: /^gpu-02/ }))
    await click('开始测试')
    await waitFor(() => expect(writes()[0]?.body).toEqual({ action: 'comm_test', nodes: ['gpu-02'] }))
  })
})

describe('服务账号', () => {
  it('能管哪些项目没有默认值，建好接着建令牌', async () => {
    openApp('admin', '#/users/services')
    await click('新建服务账号')
    await fill('名字', 'nightly')
    const create = screen.getByRole<HTMLButtonElement>('button', { name: '创建，下一步建令牌' })
    expect(create.disabled).toBe(true)
    await userEvent.click(screen.getByRole('radio', { name: '指定的项目' }))
    expect(create.disabled).toBe(true)
    await userEvent.click(await screen.findByRole('checkbox', { name: 'speech' }))
    await click('创建，下一步建令牌')
    await waitFor(() => expect(writes()[0]).toMatchObject({ method: 'POST', path: '/service-accounts', body: { name: 'nightly', role: 'operator', projects: ['speech'] } }))
    expect(await screen.findByRole('dialog', { name: 'nightly 的令牌' })).toBeTruthy()
    await click('新建令牌')
    expect(await screen.findByText(/^ysa-/)).toBeTruthy()
    expect(writes()[1]).toMatchObject({ path: '/service-accounts/nightly/tokens', body: { days: 90 } })
    expect(screen.getByText(/yaihub apply --yes/)).toBeTruthy()
  })
  it('两个令牌都在用时，先吊销一个才能建新的', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/users/services')
    expect((await screen.findByText('还有 5 天到期')).closest('tr')?.textContent).toMatch(/release-pipeline.*\d+ 分钟前用过.*还没用过/)
    expect(screen.getByText('cost-report').closest('tr')?.textContent).toMatch(/全部项目.*已过期/)
    await rowAction(user, 'release-pipeline', '管理令牌')
    const create = () => screen.findByRole<HTMLButtonElement>('button', { name: '新建令牌' })
    expect((await create()).disabled).toBe(true)
    await user.click(screen.getAllByRole('button', { name: '吊销' })[0] as HTMLElement)
    const box = await confirmBox('吊销这个令牌？')
    expect(box.getByText(/\d+ 分钟前用过/)).toBeTruthy()
    await user.click(box.getByRole('button', { name: '吊销' }))
    await waitFor(() => expect(writes()[0]).toMatchObject({ method: 'DELETE', path: '/service-accounts/release-pipeline/tokens/st1' }))
    await waitFor(async () => expect((await create()).disabled).toBe(false))
  })
  it('停用', async () => {
    openApp('admin', '#/users/services')
    await rowAction(userEvent.setup(), 'cost-report', '编辑')
    await userEvent.click(await screen.findByRole('checkbox', { name: /停用/ }))
    await click('保存')
    await waitFor(() => expect(writes()[0]).toMatchObject({ method: 'PUT', body: { name: 'cost-report', role: 'viewer', allProjects: true, disabled: true } }))
  })
})
