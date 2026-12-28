// SPDX-License-Identifier: Apache-2.0
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { App } from '../src/App.tsx'
import { getToken, setToken } from '../src/api/session.ts'
import { confirmBox, openApp, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const button = (name: string | RegExp) => screen.getByRole('button', { name })
const writes = () => server.calls.filter((c) => c.method !== 'GET')

describe('登录', () => {
  it('密码不对时说明原因，登录后保存令牌', async () => {
    const user = userEvent.setup()
    render(<App />)
    await user.type(screen.getByLabelText('密码'), 'wrong')
    await user.click(button('登录'))
    expect((await screen.findByRole('alert')).textContent).toContain('用户名或密码不对')
    await user.clear(screen.getByLabelText('密码'))
    await user.type(screen.getByLabelText('密码'), 'yaihub123')
    await user.click(button('登录'))
    expect(await screen.findByRole('heading', { name: /件事需要处理/ })).toBeTruthy()
    expect(getToken()).toBe('mock-admin')
  })
  it('令牌失效时回到登录页', async () => {
    setToken('expired')
    render(<App />)
    expect(await screen.findByLabelText('密码')).toBeTruthy()
    expect(getToken()).toBeNull()
  })
  it('初始密码必须先改', async () => {
    const user = userEvent.setup()
    openApp('newcomer', '#/deployments')
    await screen.findByRole('heading', { name: '先修改密码' })
    expect(screen.queryByRole('navigation')).toBeNull()
    await user.type(screen.getByLabelText('当前密码'), 'yaihub123')
    await user.type(screen.getByLabelText(/^新密码/), 'new-password-1')
    await user.type(screen.getByLabelText('再输入一次新密码'), 'new-password-1')
    await user.click(button('修改密码'))
    expect(await screen.findByRole('heading', { name: '部署' })).toBeTruthy()
  })
})

describe('角色', () => {
  it('只读用户不能写，看不到用户管理', async () => {
    openApp('viewer', '#/deployments/qwen4-35b-a3b')
    const remove = await screen.findByRole<HTMLButtonElement>('button', { name: '删除' })
    expect(remove.disabled).toBe(true)
    expect(remove.title).toBe('需要运维角色')
    expect(screen.queryByRole('link', { name: '用户与角色' })).toBeNull()
  })
  it('运维可以排空，不能移除节点和改设置', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/nodes/gpu-06')
    expect((await screen.findByRole<HTMLButtonElement>('button', { name: '排空' })).disabled).toBe(false)
    await user.click(button('更多'))
    for (const name of ['移除节点', '节点设置']) {
      const item = await screen.findByRole('menuitem', { name })
      expect([item.getAttribute('aria-disabled'), item.title]).toEqual(['true', '需要管理员角色'])
    }
  })
})

describe('失败诊断', () => {
  it('显示原因、关键日志、建议，一键按建议重试', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/deployments/glm-5.3-flash')
    expect(await screen.findByRole('heading', { name: /副本 #2 失败：显存不足/ })).toBeTruthy()
    expect(screen.getAllByText(/OutOfMemoryError/).length).toBeGreaterThan(0)
    expect(screen.getByText(/--max-model-len=131072 改为 --max-model-len=65536/)).toBeTruthy()
    await user.click(button('把上下文降到 65536 并重试'))
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(writes()[0]).toMatchObject({
      method: 'PUT', path: '/deployments/glm-5.3-flash', body: { version: 5, spec: { args: ['--enable-prefix-caching', '--max-model-len=65536'] } },
    })
    await waitFor(() => expect(screen.queryByRole('heading', { name: /显存不足/ })).toBeNull())
    expect(screen.getByLabelText('启动阶段').children).toHaveLength(7)
  })
})

describe('需要确认的中断', () => {
  const openRollback = async (user: ReturnType<typeof userEvent.setup>) => {
    openApp('admin', '#/deployments/qwen3-embedding-8b/revisions')
    await user.click(await screen.findByRole('button', { name: '回滚到此' }))
    await user.click((await confirmBox('回滚到修订 1？')).getByRole('button', { name: '回滚' }))
    return confirmBox('这次操作会中断服务')
  }
  it('确认后带 allowDowntime 重发', async () => {
    const user = userEvent.setup()
    const dialog = await openRollback(user)
    await user.click(dialog.getByRole('button', { name: '允许中断并继续' }))
    await waitFor(() => expect(writes()).toHaveLength(2))
    expect(writes().map((c) => c.body)).toEqual([{ action: 'rollback', revision: 1 }, { action: 'rollback', revision: 1, allowDowntime: true }])
  })
  it('取消后不重发', async () => {
    const user = userEvent.setup()
    const dialog = await openRollback(user)
    await user.click(dialog.getByRole('button', { name: '取消' }))
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull())
    expect(writes()).toHaveLength(1)
  })
  it('离开页面时关掉确认框，不重发；弹窗打开时不再打开搜索', async () => {
    const user = userEvent.setup()
    await openRollback(user)
    await user.keyboard('{Meta>}k{/Meta}')
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.getAllByRole('alertdialog')).toHaveLength(1)
    location.hash = '#/services'
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull())
    expect(writes()).toHaveLength(1)
  })
})

it('别人先改了部署时，提示重新加载', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/deploy-edit/qwen4-35b-a3b')
  const count = await screen.findByLabelText<HTMLInputElement>('副本数')
  await user.clear(count)
  await user.type(count, '1')
  const d = server.mock.state.deployments[0]
  if (d) Object.assign(d, { version: 9, replicas: 5 })
  await user.click(button('保存并更新'))
  await user.click((await confirmBox('没有保存：内容已经变化')).getByRole('button', { name: '重新加载' }))
  await waitFor(() => expect(screen.getByLabelText<HTMLInputElement>('副本数').value).toBe('5'))
})

describe('新建部署', () => {
  it('识别失败不拦截；算卡数；实时预览；直接填镜像', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/deploy-new')
    await user.type(await screen.findByLabelText('仓库名'), 'org/private-model')
    expect(await screen.findByText(/仍可部署，启动后由引擎判断/, undefined, { timeout: 3000 })).toBeTruthy()
    await user.type(screen.getByLabelText('或直接填镜像（可选）'), 'vllm/vllm-openai:nightly')
    const tp = screen.getByLabelText('张量并行（tp）')
    await user.clear(tp)
    await user.type(tp, '4')
    expect(screen.getByTestId('devices').textContent).toBe('4')
    await waitFor(() => expect(screen.getByText(/--tensor-parallel-size=4/).textContent).toContain('vllm/vllm-openai:nightly'), { timeout: 3000 })
    const pp = screen.getByLabelText('流水线并行（pp）')
    await user.clear(pp)
    await user.type(pp, '4')
    expect(screen.getByText(/每个副本预计由 2 个成员组成/)).toBeTruthy()
    expect((button('创建部署') as HTMLButtonElement).disabled).toBe(false)
    await user.click(button('创建部署'))
    expect(await screen.findByRole('heading', { name: /private-model/ })).toBeTruthy()
    expect(writes().filter((c) => !/preview|identify/.test(c.path)).map((c) => c.path)).toEqual(['/deployments', '/services'])
    expect(server.mock.state.deployments.at(-1)?.spec).toMatchObject({ image: 'vllm/vllm-openai:nightly', resources: { layout: { tp: 4, pp: 4 } } })
  })
})

it('失联节点显示倒计时，可以再等', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/nodes/gpu-05')
  expect((await screen.findByRole('timer')).textContent).toMatch(/秒|分/)
  await user.click(button('再等 10 分钟'))
  await waitFor(() => expect(writes()[0]?.body).toEqual({ action: 'wait', minutes: 10 }))
  await waitFor(() => expect(screen.getByRole('timer').textContent).toMatch(/^1[01] 分/))
})

it('体验页流式显示回答，并注明由哪个副本处理', async () => {
  const user = userEvent.setup()
  openApp('zhang', '#/playground?service=qwen4')
  await user.type(await screen.findByLabelText('消息'), '介绍长城')
  await user.click(button('发送'))
  expect((await screen.findByTestId('handled-by')).textContent).toContain('qwen4-35b-a3b 的副本 #1')
  expect(screen.getByText(/世界文化遗产/)).toBeTruthy()
  expect(server.calls.find((c) => c.path === '/playground/v1/chat/completions')?.body).toMatchObject({ model: 'qwen4', stream: true })
})

it('新增引擎版本复制上一版，只改镜像', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/engines/vllm')
  await user.click(await screen.findByRole('button', { name: '新增版本' }))
  const image = screen.getByLabelText('镜像')
  await user.clear(image)
  await user.type(image, 'vllm/vllm-openai:v0.36.0')
  await user.clear(screen.getByLabelText('版本名'))
  await user.type(screen.getByLabelText('版本名'), 'v0.36.0')
  await user.click(button('保存'))
  await waitFor(() => expect(server.mock.state.engines[0]?.versions[0]).toBe('v0.36.0'))
  const added = server.mock.state.versions.at(-1)
  expect(added?.spec.image).toBe('vllm/vllm-openai:v0.36.0')
  expect(added?.yaml).toContain('--tensor-parallel-size={{tp}}')
})

it('远程目录有新内容时在引擎页提示，看过变化、确认后才生效；没有外网时选文件', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/engines/vllm')
  expect(await screen.findByText(/远程目录里有 2 处新内容/)).toBeTruthy()
  await user.click(button('查看'))
  const dialog = within(await screen.findByRole('dialog', { name: '更新目录' }))
  await user.click(dialog.getByRole('button', { name: '检查更新' }))
  expect(await dialog.findByText('模型配方：新增 Qwen4；修改 DeepSeek-V3.2')).toBeTruthy()
  expect(server.mock.state.catalog.updated).toBeUndefined()

  await user.upload(dialog.getByLabelText('目录文件'), new File(['{"payload":"x"}'], 'catalog.json', { type: 'application/json' }))
  await waitFor(() => expect(writes().at(-1)?.body).toEqual({ catalog: '{"payload":"x"}' }))
  await user.click(await dialog.findByRole('button', { name: '确认生效' }))
  await waitFor(() => expect(server.mock.state.catalog.updated).toBe(true))
  expect(server.calls.find((c) => c.path === '/engines/refresh' && (c.body as { confirm?: string }).confirm)?.body).toEqual({ catalog: '{"payload":"x"}', confirm: 'sha256:51ab' })
  await waitFor(() => expect(screen.queryByText(/处新内容/)).toBeNull())
})

it('没有填公钥时不能更新目录，说明去哪里填', async () => {
  const user = userEvent.setup()
  server.mock.state.settings.catalogUrl = server.mock.state.settings.catalogPublicKey = undefined
  server.mock.state.catalog = { enabled: false, released: new Date().toISOString(), changes: [] }
  openApp('admin', '#/engines')
  await user.click(await screen.findByRole('button', { name: '更新目录' }))
  const dialog = within(await screen.findByRole('dialog', { name: '更新目录' }))
  expect(dialog.getByText(/还没有填签名公钥/)).toBeTruthy()
  expect(dialog.getByRole<HTMLButtonElement>('button', { name: '检查更新' }).disabled).toBe(true)
  expect(dialog.getByRole<HTMLButtonElement>('button', { name: '选择文件' }).disabled).toBe(true)
})

it('官方配方可以从文件导入', async () => {
  const user = userEvent.setup({ applyAccept: false })
  openApp('admin', '#/settings/platform')
  await screen.findByRole('button', { name: '从文件导入' })
  await user.upload(screen.getByLabelText('官方配方文件'), new File(['x'], 'vllm-recipes.json.gz'))
  await waitFor(() => expect(server.calls.some((c) => c.method === 'POST' && c.path === '/recipes/upstream/import')).toBe(true))
  expect(await screen.findByText('官方配方已更新')).toBeTruthy()
})

it('API 密钥明文只显示一次', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/keys')
  await user.click(await screen.findByRole('button', { name: '新建密钥' }))
  await user.type(screen.getByLabelText('名称'), '新应用')
  await user.click(button('创建'))
  expect(await screen.findByText(/^yk_5d1c9b0e/)).toBeTruthy()
  await user.click(button('已保存，关闭'))
  expect(screen.queryByText(/^yk_5d1c9b0e/)).toBeNull()
})

it('导出 CSV 带令牌和筛选条件', async () => {
  const user = userEvent.setup()
  const saved = vi.fn(() => 'blob:x')
  vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: saved, revokeObjectURL: vi.fn() }))
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined)
  openApp('admin', '#/audit')
  await user.type(await screen.findByLabelText('操作人'), 'zhang')
  await waitFor(() => expect(server.calls.some((c) => c.path.includes('actor=zhang'))).toBe(true))
  await user.click(button('导出 CSV'))
  await waitFor(() => expect(saved).toHaveBeenCalled())
  expect(server.calls.at(-1)?.path ?? '').toBeTruthy()
  expect(server.calls.some((c) => c.path.includes('actor=zhang') && c.path.includes('format=csv'))).toBe(true)
})

const PAGES = ['hub', 'deploy?source=modelscope&model=Qwen%2FQwen3-8B', 'deploy-new', 'deploy-new?from=qwen4-35b-a3b', 'overview', 'services', 'deployments', 'models', 'models/m2', 'models/m4', 'nodes', 'nodes/gpu-01', 'nodes/gpu-01/inventory', 'nodes/gpu-02/caches', 'nodes/gpu-02/checks', 'nodes/gpu-01/metrics',
  'nodes/gpu-02/config', 'deployments/qwen3.8-27b', 'deployments/qwen4-35b-a3b/metrics', 'deployments/qwen4-35b-a3b/yaml', 'engines', 'playground', 'keys', 'users', 'audit', 'usage', 'requests', 'requests?q=order-7', 'settings', 'settings/platform',
  'settings/environment', 'settings/secrets', 'settings/delivery', 'settings/backup', 'users/services', 'users/roles', 'users/identity', 'settings/identity', 'settings/channels', 'settings/logs', 'projects', 'projects/speech', 'pools', 'pools/prod', 'voices', 'bench', 'bench/b2', 'tune/t1',
  'deployments/qwen4-35b-a3b/capacity', 'deployments/glm-5.3-flash/capacity', 'deployments/qwen3-asr-1.7b']
it('在页面之间切换', async () => {
  openApp('admin', '#/overview')
  await screen.findByRole('heading', { level: 1, name: /件事/ })
  for (const [hash, title] of [['#/services', '服务'], ['#/keys', 'API 密钥'], ['#/overview', /件事/]] as const) {
    location.hash = hash
    expect(await screen.findByRole('heading', { level: 1, name: title })).toBeTruthy()
  }
})
it.each(PAGES)('%s 能打开', async (page) => {
  openApp('admin', `#/${page}`)
  await screen.findByRole('heading', { level: 1 })
  await waitFor(() => expect(screen.queryByText('正在加载')).toBeNull())
  expect(screen.queryByText('读取失败')).toBeNull()
})
