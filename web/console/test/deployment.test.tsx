// SPDX-License-Identifier: Apache-2.0
// 部署详情：启动阶段、滚动更新进度、五个标签页、“接近上限”（1A-K4）。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { parse } from 'yaml'
import { PHASES } from '../src/ui/phases.tsx'
import { choose, confirmBox, fact, openApp, panel, row, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const button = (name: string | RegExp) => screen.getByRole('button', { name })
const click = async (name: string | RegExp) => userEvent.setup().click(await screen.findByRole('button', { name }))
const writes = () => server.calls.filter((c) => c.method !== 'GET')
const member = (id: string) => {
  const m = server.mock.state.replicas.find((r) => r.id === id)?.members[0]
  if (!m) throw new Error(`没有副本 ${id}`)
  return m
}
const steps = async () => within(await screen.findByLabelText('启动阶段')).getAllByRole('listitem')

describe('启动阶段', () => {
  const names = ['准备镜像', '准备模型', '启动前检查', '创建容器', '加载权重', '就绪', '加入网关']
  it.each(names.map((name, at) => [name, at] as const))('停在“%s”时，之前的完成，之后的还没开始', async (_, at) => {
    Object.assign(member('qwen3.8-27b-r4'), { phase: PHASES[at]?.[0], progress: 0.4 })
    openApp('admin', '#/deployments/qwen3.8-27b')
    const items = await steps()
    expect(items.map((li) => li.textContent)).toEqual(names.map((name, i) => `${i + 1} ${name}${i < at ? ' · 完成' : i === at ? ' · 40%' : ''}`))
    expect(items.map((li) => within(li).getByRole('meter').getAttribute('aria-valuenow'))).toEqual(names.map((_n, i) => String(i < at ? 100 : i === at ? 40 : 0)))
    expect(items.findIndex((li) => li.getAttribute('aria-current') === 'step')).toBe(at)
  })
  it('没有进度时写“进行中”；失败时标出是哪一步', async () => {
    Object.assign(member('qwen3.8-27b-r4'), { phase: 'ready', progress: undefined })
    openApp('admin', '#/deployments/qwen3.8-27b')
    expect((await steps())[5]?.textContent).toBe('6 就绪 · 进行中')
    location.hash = '#/deployments/glm-5.3-flash'
    await screen.findByRole('heading', { name: /显存不足/ })
    const items = await steps()
    expect(items[4]?.textContent).toBe('5 加载权重 · 失败')
    expect(items[5]?.textContent).toBe('6 就绪')
  })
})

describe('滚动更新', () => {
  it('显示已替换几个、新副本到哪一步，随事件前进，完成后消失', async () => {
    openApp('admin', '#/deployments/qwen3.8-27b')
    expect(await screen.findByRole('heading', { name: '正在滚动更新：修订 3 → 4' })).toBeTruthy()
    expect(screen.getByText('已替换 1 / 2 个副本')).toBeTruthy()
    expect(screen.getByRole('meter', { name: '滚动更新进度' }).getAttribute('aria-valuenow')).toBe('50')
    expect(screen.getByText(/^新副本 #4 在 gpu-03/).textContent).toBe('新副本 #4 在 gpu-03：加载权重 62%')

    const d = server.mock.state.deployments.find((x) => x.name === 'qwen3.8-27b')
    const event = () => server.mock.handle(new Request('http://mock/api/v1/nodes/gpu-01/actions', { method: 'POST', headers: { Authorization: 'Bearer mock-admin' }, body: '{"action":"connectivity"}' }))
    if (d?.rollout) d.rollout.updated = 2
    await event()
    expect(await screen.findByText('已替换 2 / 2 个副本', undefined, { timeout: 3000 })).toBeTruthy()
    if (d) Object.assign(d, { rollout: undefined, state: 'running' })
    await event()
    await waitFor(() => expect(screen.queryByRole('meter', { name: '滚动更新进度' })).toBeNull(), { timeout: 3000 })
  })
  it('没有空闲的卡时说明原因，确认后才允许中断', async () => {
    openApp('admin', '#/deployments/qwen3-embedding-8b')
    expect(await screen.findByRole('heading', { name: '滚动更新在等待：修订 1 → 2' })).toBeTruthy()
    expect(screen.getByText(/没有空闲的卡放新副本/)).toBeTruthy()
    await click('允许中断并继续')
    expect(writes()).toHaveLength(0)
    await userEvent.setup().click((await confirmBox('允许先停旧副本？')).getByRole('button', { name: '允许中断并继续' }))
    await waitFor(() => expect(writes().map((c) => [c.path, c.body])).toEqual([['/deployments/qwen3-embedding-8b/actions', { action: 'allowDowntime' }]]))
    expect(await screen.findByRole('heading', { name: '正在滚动更新：修订 1 → 2' })).toBeTruthy()
  })
})

describe('标签页', () => {
  it('副本：节点、卡、引擎状态、等价命令和放置原因；重启要确认', async () => {
    openApp('admin', '#/deployments/qwen4-35b-a3b')
    const p = await panel('副本 #1')
    expect(p.getByText('运行中')).toBeTruthy()
    expect(['节点', '加速卡', '在途请求', '运行 / 排队', 'KV 缓存', '内存'].map((k) => fact(p, k))).toEqual(['gpu-01', '卡 0、1', '4', '7 / 4', '93%', '21 GiB'])
    expect(p.getByText(/docker run -d --name yaihub-qwen4-35b-a3b-r1/).textContent).toContain('--api-key=<已隐藏>')
    expect(p.getByText('所选的卡之间是 NVLink')).toBeTruthy()
    const user = userEvent.setup()
    await user.click(p.getByRole('button', { name: '重启' }))
    await user.click((await confirmBox('重启副本 #1？')).getByRole('button', { name: '重启' }))
    await waitFor(() => expect(writes().map((c) => c.path)).toEqual(['/deployments/qwen4-35b-a3b/replicas/qwen4-35b-a3b-r1/restart']))
    expect((await steps())[3]?.getAttribute('aria-current')).toBe('step')
  })
  it('副本：排空中的写明剩余请求，等待资源的写明原因', async () => {
    openApp('admin', '#/deployments/qwen3.8-27b')
    expect((await panel('副本 #1')).getByText(/还有 2 个在途请求/).textContent).toMatch(/最晚 \d\d:\d\d 停止$/)
    location.hash = '#/deployments/deepseek-r1'
    expect(await screen.findByRole('heading', { name: '正在等待资源' })).toBeTruthy()
    expect((await panel('副本 #1')).getByText('没有节点同时空闲 8 张卡')).toBeTruthy()
  })
  it('指标：当前值汇总全部副本，图表能看数值，能换时间范围', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/deployments/qwen4-35b-a3b/metrics')
    const value = (label: string) => screen.getByText(label, { selector: 'dt' }).nextElementSibling?.textContent
    await waitFor(() => expect(value('运行中请求')).toBe('15'))
    expect([value('排队请求'), value('KV 缓存'), value('抢占次数')]).toEqual(['8', '93%', '0'])
    const kv = await panel(/KV 缓存/)
    await user.click(kv.getByRole('button', { name: '以表格查看' }))
    expect(kv.getAllByRole('columnheader').map((h) => h.textContent)).toEqual(['时间', '副本 #1', '副本 #2'])
    expect(kv.getAllByRole('row')).toHaveLength(61)
    await choose(user, screen.getByRole('combobox', { name: '时间范围' }), '近 6 小时')
    await waitFor(() => expect(server.calls.some((c) => c.path === '/deployments/qwen4-35b-a3b/metrics?minutes=360')).toBe(true))
  })
  it('修订：标出当前，能对比，能回滚', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/deployments/glm-5.3-flash/revisions')
    const list = await panel('修订记录')
    expect(list.getAllByText(/^修订 \d$/).map((x) => x.textContent)).toEqual(['修订 2', '修订 1'])
    expect(list.getAllByText('当前')).toHaveLength(1)
    const diff = await panel('对比')
    await diff.findByText('engineVersion')
    expect(row(diff, 'engineVersion')).toEqual(['engineVersion', 'v0.34.0', 'v0.35.0'])
    expect(row(diff, 'args')).toEqual(['args', '["--max-model-len=16384"]', '["--max-model-len=131072","--enable-prefix-caching"]'])
    await user.click(list.getByRole('button', { name: '回滚到此' }))
    const dialog = (await confirmBox('回滚到修订 1？'))
    expect(dialog.getByText(/上一次实测的冷启动时间是 3 分 4 秒/)).toBeTruthy()
    await user.click(dialog.getByRole('button', { name: '回滚' }))
    await waitFor(() => expect(writes().map((c) => c.body)).toEqual([{ action: 'rollback', revision: 1 }]))
    expect(await (await panel('修订记录')).findByText('修订 3')).toBeTruthy()
  })
  it('YAML：和部署的配置一致，可以直接 apply', async () => {
    openApp('admin', '#/deployments/qwen4-35b-a3b/yaml')
    const text = (await screen.findByText(/^kind: Deployment/)).textContent ?? ''
    const d = server.mock.state.deployments.find((x) => x.name === 'qwen4-35b-a3b')
    expect(parse(text)).toEqual(JSON.parse(JSON.stringify({ kind: 'Deployment', name: d?.name, project: 'default', replicas: 2, priority: 10, maxInflight: 48, ...d?.spec })))
  })
})

describe('日志', () => {
  const sockets: FakeSocket[] = []
  class FakeSocket {
    onopen?: () => void
    onmessage?: (e: { data: string }) => void
    onclose?: () => void
    closed = false
    readonly url: URL
    readonly protocols: string[]
    constructor(url: URL, protocols: string[]) {
      this.url = url
      this.protocols = protocols
      sockets.push(this)
      setTimeout(() => {
        this.onopen?.()
        const name = decodeURIComponent(url.pathname.split('/')[4] ?? '')
        for (const line of server.mock.logs(name, url.searchParams.get('replica'))) this.onmessage?.({ data: JSON.stringify(line) })
      })
    }
    close() {
      this.closed = true
    }
  }
  beforeEach(() => {
    sockets.length = 0
    vi.stubGlobal('WebSocket', FakeSocket)
  })
  it('实时显示，报错的行标红；能只看一个副本；断开后可以重连', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/deployments/glm-5.3-flash/logs')
    const log = await screen.findByLabelText('日志')
    await waitFor(() => expect(log.textContent).toContain('OutOfMemoryError'))
    expect(log.textContent).toContain('glm-5.3-flash-r1')
    expect(within(log).getByText(/OutOfMemoryError/).className).toBe('error')
    expect(sockets[0]?.protocols).toEqual(['yaihub', 'bearer.mock-admin'])
    expect(sockets[0]?.url.searchParams.get('follow')).toBe('true')

    await choose(user, screen.getByRole('combobox', { name: '副本' }), /^副本 #1/)
    await waitFor(() => expect(screen.getByLabelText('日志').textContent).toContain('server is ready'))
    expect(screen.getByLabelText('日志').textContent).not.toContain('OutOfMemoryError')
    expect(sockets[0]?.closed).toBe(true)
    const now = sockets.at(-1)
    expect(now?.url.searchParams.get('replica')).toBe('glm-5.3-flash-r1')

    now?.onclose?.()
    expect(await screen.findByText('连接已断开')).toBeTruthy()
    const before = sockets.length
    await user.click(button('重新连接'))
    await waitFor(() => expect(sockets.length).toBe(before + 1))
    expect(await screen.findByText('实时')).toBeTruthy()
  })
  it('从副本卡片点进来，只看这个副本', async () => {
    openApp('admin', '#/deployments/qwen4-35b-a3b')
    await userEvent.setup().click((await panel('副本 #2')).getByRole('link', { name: '日志' }))
    await waitFor(() => expect(sockets.at(-1)?.url.searchParams.get('replica')).toBe('qwen4-35b-a3b-r2'))
    expect(screen.getByRole('combobox', { name: '副本' }).textContent).toMatch(/^副本 #2/)
  })
})

it('“接近上限”在列表和详情都有标记，说明原因，可以直接加副本', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/deployments')
  const table = await screen.findByRole('table')
  const line = (name: string) => within(within(table).getByRole('link', { name }).closest('tr') as HTMLElement)
  expect(line('qwen4-35b-a3b').getByText('接近上限')).toBeTruthy()
  expect(line('qwen3-asr-1.7b').queryByText('接近上限')).toBeNull()
  location.hash = '#/deployments/qwen4-35b-a3b'
  expect(await screen.findByText(/排队请求持续大于 0 已超过 1 分钟/)).toBeTruthy()
  await user.click(button('增加副本'))
  const dialog = within(await screen.findByRole('dialog', { name: '扩缩 qwen4-35b-a3b' }))
  await user.clear(dialog.getByLabelText(/^副本数/))
  await user.type(dialog.getByLabelText(/^副本数/), '3')
  await user.click(dialog.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(writes().map((c) => c.body)).toEqual([{ action: 'scale', replicas: 3 }]))
})
