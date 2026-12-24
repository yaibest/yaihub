// SPDX-License-Identifier: Apache-2.0
// 添加节点、加速卡、盘点、缓存、验收与连通性、生效配置、失联倒计时（1A-K7）。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { choose, confirmBox, fact, openApp, panel, row, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const click = async (name: string | RegExp) => userEvent.setup().click(await screen.findByRole('button', { name }))
const writes = () => server.calls.filter((c) => c.method !== 'GET')
const sent = () => writes().map((c) => [c.path, c.body])
const node = (name: string) => {
  const n = server.mock.state.nodes.find((x) => x.name === name)
  if (!n) throw new Error(`没有节点 ${name}`)
  return n
}
const cells = (r: HTMLElement) => within(r).getAllByRole('cell').map((c) => c.textContent)

describe('添加节点', () => {
  it('给出一条命令和有效期；节点连上后显示识别到的硬件', async () => {
    openApp('admin', '#/nodes')
    await click('添加节点')
    const dialog = within(await screen.findByRole('dialog', { name: '添加节点' }))
    const command = (await dialog.findByText(/^docker run -d --name yaihub-node/)).textContent
    expect(command).toContain('ynt_8f3k2q9x7m4w')
    expect(dialog.getByText(/令牌还有 (59 分|1 小时|60 分钟).*有效，只能使用一次/)).toBeTruthy()
    expect(sent()).toEqual([['/node-tokens', { ttlMinutes: 60 }]])
    expect(dialog.getByText('等待节点连接…')).toBeTruthy()

    server.mock.state.nodes.push({ ...node('gpu-04'), name: 'gpu-07' })
    await server.mock.handle(new Request('http://mock/api/v1/nodes/gpu-07/actions', { method: 'POST', headers: { Authorization: 'Bearer mock-admin' }, body: '{"action":"connectivity"}' }))
    expect(await dialog.findByText('gpu-07 已连接', undefined, { timeout: 3000 })).toBeTruthy()
    expect(dialog.getByText(/NVIDIA A100-SXM4-40GB × 4 · 驱动 580\.65\.06/)).toBeTruthy()
  })
  it('从总览的链接进来直接打开；可以重新生成命令', async () => {
    openApp('admin', '#/overview')
    await screen.findByRole('heading', { level: 1, name: /件事/ })
    location.hash = '#/nodes?add'
    const dialog = within(await screen.findByRole('dialog', { name: '添加节点' }))
    await userEvent.setup().click(await dialog.findByRole('button', { name: '重新生成' }))
    await waitFor(() => expect(writes()).toHaveLength(2))
  })
  it('运维不能添加', async () => {
    openApp('zhang', '#/nodes')
    expect((await screen.findByRole<HTMLButtonElement>('button', { name: '添加节点' })).disabled).toBe(true)
  })
})

describe('加速卡', () => {
  it('每张卡有健康、显存、利用率、温度、功耗和占用它的部署', async () => {
    openApp('admin', '#/nodes/gpu-01')
    const rows = (await screen.findAllByRole('row')).slice(1)
    expect(rows).toHaveLength(8)
    expect(cells(rows[1] as HTMLElement).slice(0, 7)).toEqual(['卡 1NVIDIA H100 80GB HBM3', '正常', '69.6 GiB / 80 GiB', '65%', '59°C', '489 W', 'qwen4-35b-a3b'])
    expect(within(rows[1] as HTMLElement).getByRole('meter', { name: '显存占用' }).getAttribute('aria-valuenow')).toBe('87')
    expect(cells(rows[7] as HTMLElement)[6]).toBe('空闲')
  })
  it('降级和故障写明原因；故障要手动恢复', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/nodes/gpu-04')
    expect(await screen.findByText(/ECC 错误 24 小时内增加/)).toBeTruthy()
    expect(screen.getByText('降级')).toBeTruthy()
    location.hash = '#/nodes/gpu-06'
    expect(await screen.findByText('Xid 79：加速卡从总线上掉线')).toBeTruthy()
    await user.click(screen.getByRole('button', { name: '恢复' }))
    await user.click((await confirmBox('恢复卡 2？')).getByRole('button', { name: '恢复' }))
    await waitFor(() => expect(screen.queryByText('Xid 79：加速卡从总线上掉线')).toBeNull())
    expect(sent()).toEqual([[`/nodes/gpu-06/devices/${node('gpu-06').devices[2]?.uuid}/actions`, { action: 'recover' }]])
  })
  it('失联时不显示旧的显存数据', async () => {
    openApp('admin', '#/nodes/gpu-05')
    expect(cells((await screen.findAllByRole('row'))[1] as HTMLElement).slice(2, 6)).toEqual(['未知', '—', '—', '—'])
  })
})

it('盘点：机器、软件、磁盘、网卡、NUMA 和卡间连接', async () => {
  openApp('admin', '#/nodes/gpu-04/inventory')
  const machine = await panel('机器与软件')
  expect(['主机名', 'CPU', 'CPU 核数', '内存', '系统', '内核', '架构', 'Docker', 'Container Toolkit', 'Fabric Manager', '驱动', '最高 CUDA', '时间偏差'].map((k) => fact(machine, k))).toEqual([
    'gpu-04.corp', 'Intel Xeon Platinum 8480+', '112', '1,024 GiB', 'Ubuntu 24.04.3 LTS', '6.8.0-64-generic', 'x86_64', '28.3.2', '1.18.0', '不需要', '580.65.06', '13.0', '12 ms',
  ])
  const disk = await panel('模型缓存磁盘')
  expect(disk.getByText('剩余 1.3 TB，共 3.8 TB')).toBeTruthy()
  expect(disk.getByText('/var/lib/yaihub · xfs · 顺序读 6,820 MB/秒')).toBeTruthy()
  expect(row(await panel('网卡'), /^ibs2/)).toEqual(['ibs2mlx5_0', '10.10.1.14', 'InfiniBand', '400 Gb/秒', '1'])
  const numa = await panel('NUMA')
  expect(numa.getByText(/CPU 56-111 · 512 GiB/).closest('.item')?.textContent).toContain('卡 2、3')
  const links = (await panel('卡与卡之间的连接')).getAllByRole('row').slice(1).map(cells)
  expect(links[0]).toEqual(['卡 0', '—', '同 CPU', '跨 CPU', '跨 CPU'])
  expect(links[3]).toEqual(['卡 3', '跨 CPU', '跨 CPU', '同 CPU', '—'])
})

it('缓存：列出模型、用途和镜像，可以在这里操作', async () => {
  openApp('zhang', '#/nodes/gpu-01/caches')
  const p = await panel('模型缓存')
  expect(p.getAllByRole('row').slice(1).map((r) => cells(r).slice(0, 3))).toEqual([
    ['Qwen/Qwen4-35B-A3B', '71 GB', '使用中'], ['zai-org/GLM-5.3-Flash', '212 GB', '使用中'], ['Qwen/Qwen3-TTS-1.7B', '4 GB', '固定'], ['corp/finance-llm', '30 GB', '未使用'],
  ])
  const images = await panel('引擎镜像')
  expect(images.getByText(/^vllm\/vllm-openai@sha256/).closest('.item')?.textContent).toContain('使用中 · 14.2 GB')
  await userEvent.setup().click(within(p.getByRole('link', { name: 'corp/finance-llm' }).closest('tr') as HTMLElement).getByRole('button', { name: '固定' }))
  await waitFor(() => expect(sent()).toEqual([['/models/m8/caches/gpu-01/actions', { action: 'pin' }]]))
})

describe('验收与连通性', () => {
  it('列出每项的数值，没通过的给出办法', async () => {
    openApp('viewer', '#/nodes/gpu-02/checks')
    const item = (scope: ReturnType<typeof within>, name: string) => scope.getByText(name, { selector: 'b' }).closest('.item')?.textContent
    const acceptance = await panel('验收')
    expect(item(acceptance, '单机多卡通信')).toContain('381.4 GB/秒通过')
    expect(item(acceptance, '网络')).toMatch(/检查出口带宽限速，或配置镜像站。.*21\.3 MB\/秒未通过/)
    const connectivity = await panel('连通性')
    expect(item(connectivity, '镜像仓库')).toMatch(/docker\.io.*连接超时.*配置 HTTPS 代理.*未通过/)
    // 只读用户也可以重新检查
    await userEvent.setup().click(connectivity.getByRole('button', { name: '重新检查' }))
    await waitFor(() => expect(sent()).toEqual([['/nodes/gpu-02/actions', { action: 'connectivity' }]]))
  })
  it('有副本时不能验收；空闲的节点确认后开始', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/nodes/gpu-01/checks')
    expect((await panel('验收')).getByRole<HTMLButtonElement>('button', { name: '运行验收' }).disabled).toBe(true)
    location.hash = '#/nodes/gpu-06/checks'
    await screen.findByRole('heading', { level: 1, name: /gpu-06/ })
    await user.click((await panel('验收')).getByRole('button', { name: '运行验收' }))
    await user.click((await confirmBox('运行验收？')).getByRole('button', { name: '开始验收' }))
    expect(await screen.findByText('正在运行验收：单机多卡通信')).toBeTruthy()
    expect(sent()).toEqual([['/nodes/gpu-06/actions', { action: 'acceptance' }]])
  })
})

it('生效配置：写明每个值来自哪一层，可以叠加部署', async () => {
  openApp('admin', '#/nodes/gpu-02/config')
  const p = await panel('生效配置')
  await p.findByText('httpsProxy')
  expect(row(p, 'httpsProxy')).toEqual(['httpsProxy', 'http://proxy.corp:3128', '节点'])
  expect(row(p, 'cacheHighWatermark')).toEqual(['cacheHighWatermark', '85', '全局'])
  expect(row(p, 'replicaPorts')).toEqual(['replicaPorts', '20000-24999', '默认值'])
  await choose(userEvent.setup(), p.getByRole('combobox', { name: '叠加部署的配置' }), 'qwen4-35b-a3b')
  await p.findByText('offline')
  expect(row(p, 'offline')).toEqual(['offline', 'false', '部署'])
  expect(server.calls.some((c) => c.path === '/nodes/gpu-02/effective-config?deployment=qwen4-35b-a3b')).toBe(true)
})

it('失联倒计时每秒减少，可以立即迁移', async () => {
  openApp('zhang', '#/nodes/gpu-05')
  const seconds = () => {
    const [, m, s] = /^(?:(\d+) 分(?:钟)? ?)?(?:(\d+) 秒)?$/.exec(screen.getByRole('timer').textContent ?? '') ?? []
    return Number(m ?? 0) * 60 + Number(s ?? 0)
  }
  await screen.findByRole('timer')
  const first = seconds()
  expect(first).toBeGreaterThan(60)
  await waitFor(() => expect(seconds()).toBeLessThan(first), { timeout: 3000 })
  await click('立即迁移')
  expect(await screen.findByText(/正在把上面的 1 个副本迁到其他节点/)).toBeTruthy()
  expect(sent()).toEqual([['/nodes/gpu-05/actions', { action: 'migrate' }]])
})
