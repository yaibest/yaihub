// SPDX-License-Identifier: Apache-2.0
// 省事的部署：参数表单、预设、模型广场、推荐配置、复制（2-H1 到 2-H7）。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import { PARAMS, PRESETS } from '../mock/deploy.ts'
import type { DeploymentInput, EngineParam, EngineVersion, RecommendInput } from '../src/api/types.ts'
import { freeName } from '../src/lib/deploymentForm.ts'
import { parseModel } from '../src/lib/hub.ts'
import { applyPreset, changedFrom, fromBudget, presetsFor, rangeHint, readParam, switchEngine, toPreset, writeParam } from '../src/lib/params.ts'
import { choose, confirmBox, openApp, panel, rowAction, useMockServer } from './helpers.tsx'

const vllm = PARAMS.vllm as EngineVersion['spec']
const sglang = PARAMS.sglang as EngineVersion['spec']
const param = (spec: EngineVersion['spec'], key: string): EngineParam => {
  const p = spec.params?.find((x) => x.key === key)
  if (!p) throw new Error(`没有 ${key}`)
  return p
}
const preset = (name: string) => {
  const p = PRESETS.find((x) => x.name === name)
  if (!p) throw new Error(`没有预设 ${name}`)
  return p
}

describe('参数表单和文本框是同一份内容', () => {
  const context = param(vllm, 'context_length')
  it('认得三种写法，重复时以最后一个为准', () => {
    expect(['--max-model-len=8192', '--max-model-len 8192'].map((a) => readParam(vllm, [a], context))).toEqual(['8192', '8192'])
    expect(readParam(vllm, ['--max-model-len', '8192', '--x'], context)).toBe('8192')
    expect(readParam(vllm, ['--max-model-len=1', '--max-model-len=2'], context)).toBe('2')
    expect(readParam(vllm, ['--max-model-lens=1'], context)).toBe('')
  })
  it('改值时留在原位、去掉重复的，清空时去掉，其他参数不动', () => {
    expect(writeParam(vllm, ['--a', '--max-model-len', '1', '--b=2', '--max-model-len=3'], context, '9')).toEqual(['--a', '--max-model-len=9', '--b=2'])
    expect(writeParam(vllm, ['--a'], context, '9')).toEqual(['--a', '--max-model-len=9'])
    expect(writeParam(vllm, ['--a', '--max-model-len=1'], context, '')).toEqual(['--a'])
  })
  it('含义相反的开关、选项的通用名字', () => {
    const cache = param(vllm, 'prefix_cache')
    expect(readParam(vllm, [], cache)).toBe('')
    expect(writeParam(vllm, [], cache, 'false')).toEqual(['--no-enable-prefix-caching'])
    expect(readParam(vllm, ['--no-enable-prefix-caching'], cache)).toBe('false')
    expect(writeParam(vllm, ['--no-enable-prefix-caching'], cache, 'true')).toEqual([])
    const mode = param(vllm, 'performance_mode')
    expect(writeParam(vllm, [], mode, 'low_latency')).toEqual(['--performance-mode=interactivity'])
    expect(readParam(vllm, ['--performance-mode=interactivity'], mode)).toBe('low_latency')
    expect(readParam(vllm, ['--performance-mode=warp'], mode)).toBe('warp')
  })
  it('超出范围只提示；显存占比由预算换算', () => {
    const memory = param(vllm, 'memory_fraction')
    expect([rangeHint(memory, '0.9'), rangeHint(memory, '1.5'), rangeHint(memory, '')]).toEqual([undefined, '一般不大于 0.98', undefined])
    const spec = { ...vllm, memory_budget_args: ['--gpu-memory-utilization={{memory_fraction}}'] }
    expect([fromBudget(spec, memory), fromBudget(spec, context), fromBudget(vllm, memory)]).toEqual([true, false, false])
  })
  it('换引擎时换参数名，换不过去的列出来，不认识的原样留着', () => {
    expect(switchEngine(vllm, sglang, ['--max-model-len=8192', '--performance-mode=throughput', '--gpu-memory-utilization=0.8', '--no-enable-prefix-caching', '--mine=1'])).toEqual({
      args: ['--mine=1', '--context-length=8192', '--disable-radix-cache'], lost: ['性能侧重', '显存占比'], kept: ['--mine'],
    })
  })
  it('存成预设的值用通用的写法，别的项目的预设不列出来', () => {
    const own = { ...toPreset(vllm, ['--performance-mode=interactivity', '--max-num-seqs', '16', '--no-enable-prefix-caching']) }
    expect(own).toEqual({ values: { max_concurrency: '16', performance_mode: 'low_latency', prefix_cache: 'false' }, left: [] })
    const mine = { ...preset('general'), name: 'x', project: 'red', values: own.values }
    expect(applyPreset(sglang, [], mine).args).toEqual(['--max-running-requests=16', '--disable-radix-cache'])
    expect([presetsFor([mine], 'red').length, presetsFor([mine], 'blue').length, presetsFor([preset('general')], 'blue').length]).toEqual([1, 0, 1])
  })
  it('换预设时清掉上一个预设填的，留着用户自己改的', () => {
    const first = applyPreset(vllm, ['--mine=1'], preset('low-latency'))
    expect(first.args).toEqual(['--mine=1', '--max-model-len=16384', '--max-num-seqs=16', '--performance-mode=interactivity'])
    expect(applyPreset(vllm, first.args, preset('general'), preset('low-latency')).args).toEqual(['--mine=1', '--max-model-len=32768'])
    const edited = writeParam(vllm, first.args, param(vllm, 'max_concurrency'), '20')
    expect(changedFrom(vllm, edited, preset('low-latency')).map((p) => p.key)).toEqual(['max_concurrency'])
    expect(applyPreset(vllm, edited, preset('general'), preset('low-latency')).args).toContain('--max-num-seqs=20')
    expect(applyPreset(sglang, [], preset('low-latency')).skipped).toEqual(['performance_mode'])
  })
})

it('粘贴的内容能认成模型', () => {
  const ms = (id: string, revision?: string) => ({ source: 'modelscope', id, ...(revision ? { revision } : {}) })
  const hf = (id: string, revision?: string) => ({ ...ms(id, revision), source: 'huggingface' })
  const cases: [string, unknown][] = [
    ['https://modelscope.cn/models/Qwen/Qwen3-8B', ms('Qwen/Qwen3-8B')],
    ['https://www.modelscope.cn/models/Qwen/Qwen3-8B/files?x=1', ms('Qwen/Qwen3-8B')],
    ['https://huggingface.co/Qwen/Qwen3-8B/tree/v1', hf('Qwen/Qwen3-8B', 'v1')],
    ['hf-mirror.com/Qwen/Qwen3-8B', hf('Qwen/Qwen3-8B')],
    ['https://huggingface.co/datasets/a/b', undefined],
    ['https://example.com/a/b', undefined],
    ['/data/models/x', { source: 'local', id: '/data/models/x' }],
    [' Qwen/Qwen3-8B ', ms('Qwen/Qwen3-8B')],
    ['v1.org/model', ms('v1.org/model')],
    ['Qwen3 8B', undefined],
    ['', undefined],
  ]
  expect(cases.map(([text]) => parseModel(text, 'modelscope'))).toEqual(cases.map(([, want]) => want))
})
it('名字被占用时加后缀', () => {
  expect(freeName('a', [])).toBe('a')
  expect(freeName('a', ['a', 'a-2'])).toBe('a-3')
  expect(freeName('x'.repeat(63), ['x'.repeat(63)])).toHaveLength(63)
})

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const button = (name: string | RegExp) => screen.getByRole('button', { name })
const writes = () => server.calls.filter((c) => c.method !== 'GET' && !/preview|identify|recommend/.test(c.path))
const args = () => screen.getByRole<HTMLTextAreaElement>('textbox', { name: '启动参数' }).value

describe('模型广场', () => {
  it('从“新建部署”进来，搜索、筛选，点“部署”看推荐，一次点击就部署', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/deployments')
    await user.click(await screen.findByRole('link', { name: '新建部署' }))
    const results = await panel('ModelScope')
    expect(results.queryByText('Qwen/Qwen3-Embedding-0.6B')).toBeNull() // 没搜索时先看对话模型
    expect(results.getAllByText('有配方').length).toBeGreaterThan(0)
    await user.type(screen.getByLabelText('搜索或粘贴模型'), 'qwen3 b')
    await waitFor(() => expect(server.calls.some((c) => c.path.includes('q=qwen3+b') || c.path.includes('q=qwen3%20b'))).toBe(true))
    await waitFor(async () => expect((await panel('ModelScope')).getByText('Qwen/Qwen3-Embedding-0.6B')).toBeTruthy())
    expect((await panel('ModelScope')).getByText(/放不下：约需/)).toBeTruthy()
    await user.click(screen.getByRole('checkbox', { name: '只看现在放得下的' }))
    expect((await panel('ModelScope')).queryByText('Qwen/Qwen3-235B-A22B')).toBeNull()
    const line = (await panel('ModelScope')).getByText('Qwen/Qwen3-8B').closest('tr') as HTMLElement
    await user.click(within(line).getByRole('link', { name: '部署' }))

    expect(await screen.findByRole('heading', { level: 1, name: '部署 Qwen/Qwen3-8B' })).toBeTruthy()
    const options = within(await screen.findByRole('group', { name: '推荐配置' }))
    expect(options.getAllByRole('button').map((b) => b.getAttribute('aria-pressed'))).toEqual(['false', 'true', 'false'])
    expect(screen.getByText(/满足“通用对话”/)).toBeTruthy()
    await waitFor(() => expect((button('部署') as HTMLButtonElement).disabled).toBe(false))
    await user.click(button('部署'))
    await waitFor(() => expect(location.hash).toBe('#/deployments/qwen3-8b'))
    expect(writes().map((c) => c.path)).toEqual(['/deployments', '/services'])
    expect(writes()[0]?.body).toMatchObject({ name: 'qwen3-8b', spec: { model: { source: 'modelscope', id: 'Qwen/Qwen3-8B' }, args: ['--max-model-len=32768'] } })
  })
  it('图片模型：提示不是 diffusers 格式的，推荐页不问用途', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/hub?type=image')
    const results = await panel('ModelScope')
    expect(results.getByText(/可能不能直接部署/).closest('tr')?.textContent).toContain('Comfy-Org')
    const line = results.getByText('black-forest-labs/FLUX.2-klein-4B').closest('tr') as HTMLElement
    await user.click(within(line).getByRole('link', { name: '部署' }))
    expect(await screen.findByText(/4 步就够/)).toBeTruthy()
    expect(screen.getByText(/一次只画一个请求的图/)).toBeTruthy()
    expect(screen.queryByRole('heading', { name: '用来做什么' })).toBeNull()
  })
  it('粘贴网页地址直接进入推荐，不拿去搜索', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/hub')
    await user.click(await screen.findByLabelText('搜索或粘贴模型'))
    await user.paste('https://huggingface.co/Qwen/Qwen3-0.6B')
    await user.keyboard('{Enter}')
    await waitFor(() => expect(location.hash).toBe('#/deploy?source=huggingface&model=Qwen%2FQwen3-0.6B'))
    expect(server.calls.some((c) => c.path.includes('huggingface.co'))).toBe(false)
  })
  it('上游不通时说明原因，仍能用仓库名和已缓存的模型部署', async () => {
    const handle = server.mock.handle
    server.mock.handle = async (req) => req.url.includes('/hub/models') ? new Response(JSON.stringify({ code: 'unavailable', message: '控制面无法搜索 https://modelscope.cn：超时' }), { status: 502, headers: { 'Content-Type': 'application/json' } }) : handle(req)
    openApp('zhang', '#/hub?q=corp/finance-llm')
    expect(await screen.findByText(/控制面无法搜索/)).toBeTruthy()
    expect((button('部署这个模型') as HTMLButtonElement).disabled).toBe(false)
    const own = await panel('已经在节点上')
    expect(own.getByRole('link', { name: '部署' }).getAttribute('href')).toBe('#/deploy?source=imported&model=corp%2Ffinance-llm&revision=v3')
  })
  it('只读用户能搜索，不能部署', async () => {
    openApp('viewer', '#/hub')
    const line = (await panel('ModelScope')).getByText('Qwen/Qwen3-8B').closest('tr') as HTMLElement
    expect(within(line).getByRole<HTMLButtonElement>('button', { name: '部署' }).disabled).toBe(true)
  })
})

describe('从命令导入', () => {
  const COMMAND = 'HF_TOKEN=x vllm serve Qwen/Qwen3-8B -tp 2 --mine'
  const openDialog = async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/hub')
    await user.click(await screen.findByRole('button', { name: '从命令导入' }))
    const dialog = within(await screen.findByRole('dialog', { name: '从命令导入' }))
    const paste = async (text: string) => {
      await user.clear(dialog.getByLabelText(/^启动命令/))
      await user.click(dialog.getByLabelText(/^启动命令/))
      await user.paste(text)
    }
    return { user, dialog, paste }
  }
  it('认不出时留在弹窗里说明；认出后进推荐页，命令不写进地址', async () => {
    const { user, dialog, paste } = await openDialog()
    await paste('ollama run x')
    await user.click(dialog.getByRole('button', { name: '看推荐配置' }))
    expect(await dialog.findByText(/没有认出引擎/)).toBeTruthy()
    await paste(COMMAND)
    await user.click(dialog.getByRole('button', { name: '看推荐配置' }))
    expect(await screen.findByRole('heading', { level: 1, name: '部署 Qwen/Qwen3-8B' })).toBeTruthy()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(location.hash).toMatch(/^#\/deploy\?command=\d+&source=modelscope$/)
    expect(screen.getByText('启动方式来自粘贴的命令')).toBeTruthy()
    expect(screen.getByText(/HF_TOKEN 是密钥，没有带过来/)).toBeTruthy()
    expect(server.calls.findLast((c) => c.path === '/deployments/recommend')?.body).toMatchObject({ command: COMMAND, model: { source: 'modelscope' } }) // 模型广场里选的是它
    // 换成从 Hugging Face 下载，命令还在
    await user.click(screen.getByRole('button', { name: 'Hugging Face' }))
    await waitFor(() => expect(server.calls.findLast((c) => c.path === '/deployments/recommend')?.body).toMatchObject({ command: COMMAND, model: { source: 'huggingface' } }))
  })
  it('也能原样填进表单，要确认的事列在最上面', async () => {
    const { user, dialog, paste } = await openDialog()
    await paste(COMMAND)
    await user.click(dialog.getByRole('button', { name: '原样填进表单' }))
    expect(await screen.findByRole('heading', { level: 1, name: '自定义部署' })).toBeTruthy()
    expect(screen.getByText(/HF_TOKEN 是密钥，没有带过来/)).toBeTruthy()
    expect(screen.getByLabelText<HTMLInputElement>('仓库名').value).toBe('Qwen/Qwen3-8B')
    expect(screen.getByLabelText<HTMLInputElement>('部署名').value).toBe('imported')
    expect(screen.getByLabelText<HTMLInputElement>(/^服务名/).value).toBe('chat')
    expect(args()).toBe('--max-model-len=8192\n--mine')
    expect(screen.queryByRole('dialog')).toBeNull()
  })
  it('粘贴到搜索框直接进推荐页；会加载文件的参数和有风险的参数，勾选后才能部署', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/hub')
    await user.click(await screen.findByLabelText('搜索或粘贴模型'))
    await user.paste('vllm serve org/new-model \\\n  --served-model-name chat \\\n  --chat-template ./x.jinja \\\n  --disable-log-stats')
    expect(await screen.findByRole('heading', { level: 1, name: '部署 org/new-model' })).toBeTruthy()
    expect(server.calls.some((c) => c.path.includes('served-model-name'))).toBe(false) // 没拿去搜索
    expect(screen.getByLabelText<HTMLInputElement>(/^服务名/).value).toBe('chat')
    const deploy = () => button('部署') as HTMLButtonElement
    expect(deploy().disabled).toBe(true)
    await user.click(screen.getByRole('checkbox', { name: /我信任这个仓库.*--chat-template/ }))
    expect(deploy().disabled).toBe(true)
    await user.click(screen.getByRole('checkbox', { name: /^我知道：命令关掉了日志/ }))
    await waitFor(() => expect(deploy().disabled).toBe(false))
    await user.click(deploy())
    await waitFor(() => expect(location.hash).toBe('#/deployments/new-model'))
    // 仓库里没有自带的代码，就不打开远程代码
    expect((writes()[0]?.body as DeploymentInput).spec.trustRemoteCode).toBeUndefined()
    expect(writes()[1]?.body).toMatchObject({ name: 'chat' })
  })
  it('刷新后命令没有了，说明原因', async () => {
    openApp('zhang', '#/deploy?command=nope')
    expect(await screen.findByRole('heading', { level: 1, name: '命令没有了' })).toBeTruthy()
  })
})

describe('官方的启动方式', () => {
  const asked = () => server.calls.findLast((c) => c.path === '/deployments/recommend')?.body as RecommendInput
  const open = async (id: string) => {
    openApp('zhang', `#/deploy?source=modelscope&model=${encodeURIComponent(id)}`)
    return { user: userEvent.setup(), from: await panel('启动方式') }
  }
  it('标明来源，默认选官方那一档；对照表列出每一处不同；功能和镜像能换', async () => {
    const { user, from } = await open('Qwen/Qwen3-32B')
    expect(from.getByText(/启动方式来自 vLLM 官方配方，12-23 更新/)).toBeTruthy()
    const group = within(await screen.findByRole('group', { name: '推荐配置' }))
    expect(group.getByRole('button', { name: /^官方 · 推荐/ }).getAttribute('aria-pressed')).toBe('true')
    await user.click(from.getByText('和官方命令对照：保留 2 项，加上 1 项，重新算 1 项'))
    expect(from.getAllByRole('row').slice(1).map((r) => r.textContent)).toEqual([
      expect.stringMatching(/^--tensor-parallel-size\s*21重新算/), expect.stringMatching(/^--max-model-len\s*—40960加上/),
      expect.stringMatching(/^--reasoning-parser\s*qwen3qwen3保留/), expect.stringMatching(/^--tool-call-parser\s*hermeshermes保留/),
    ])
    expect(from.getByRole('checkbox', { name: /投机解码/ }).getAttribute('aria-disabled')).toBe('true')
    expect(asked()).not.toHaveProperty('devices') // 没填就让平台定
    await user.click(from.getByRole('checkbox', { name: /^工具调用/ }))
    await waitFor(() => expect(asked().features).toEqual({ tool_calling: false }))
    expect(await from.findByText(/官方默认开/)).toBeTruthy()
    expect(from.getByText(/可能起不来/)).toBeTruthy()
    await user.click(from.getByRole('button', { name: '用官方的镜像' }))
    await waitFor(() => expect(asked()).toMatchObject({ useImage: true, features: { tool_calling: false } }))
    await user.click(await from.findByRole('button', { name: '改用引擎版本 v0.35.0' }))
    await waitFor(() => expect(asked().useImage).toBe(false))
  })
  it('副本数、卡数、机器数改了就重新算，清空恢复自动', async () => {
    const { user } = await open('Qwen/Qwen3-32B')
    await user.type(screen.getByLabelText('副本数'), '2')
    await user.type(screen.getByLabelText('每个副本几张卡'), '4')
    await user.type(screen.getByLabelText('分到几台机器'), '2')
    await waitFor(() => expect(asked()).toMatchObject({ replicas: 2, devices: 4, nodes: 2 }))
    const group = within(await screen.findByRole('group', { name: '推荐配置' }))
    await waitFor(() => expect(group.getAllByText('gpu-03、gpu-04，各 2 张').length).toBeGreaterThan(0))
    const sent = () => server.calls.findLast((c) => c.path === '/deployments/preview')?.body as DeploymentInput | undefined
    await waitFor(() => expect(sent()).toMatchObject({ replicas: 2, spec: { resources: { layout: { tp: 4, nodes: 2 } } } }))
    await user.clear(screen.getByLabelText('分到几台机器'))
    await waitFor(() => expect(asked().nodes).toBeUndefined())
  })
  it('官方没有时，列出模型说明里的命令，点一下用它', async () => {
    const { user, from } = await open('Qwen/Qwen3-Next-80B')
    expect(from.getByText('没有找到官方的启动方式，用引擎的默认参数')).toBeTruthy()
    await user.click(from.getByRole('link', { name: '用这条' }))
    expect(await screen.findByText('启动方式来自粘贴的命令')).toBeTruthy()
    expect(asked()).toMatchObject({ command: expect.stringContaining('--max-model-len 262144'), model: { source: 'modelscope' } })
  })
})

it('收藏组织后，首页显示它们最近更新的模型；能取消', async () => {
  localStorage.removeItem('yaihub.starred')
  const user = userEvent.setup()
  openApp('zhang', '#/hub?owner=Qwen')
  await user.click(await screen.findByRole('button', { name: '收藏 Qwen' }))
  expect(screen.getByRole('button', { name: '取消收藏' })).toBeTruthy()
  location.hash = '#/hub'
  const own = await panel('收藏的组织')
  expect((await own.findAllByText(/^Qwen\//)).length).toBeGreaterThan(0)
  expect(server.calls.some((c) => c.path.includes('owner=Qwen') && c.path.includes('sort=updated'))).toBe(true)
  await user.click(own.getByRole('button', { name: '取消收藏 Qwen' }))
  await waitFor(() => expect(screen.queryByText('收藏的组织')).toBeNull())
})

describe('推荐配置', () => {
  it('换用途重新算；带着选中的那一档去自定义，内容都填好', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/deploy?source=modelscope&model=Qwen%2FQwen3-8B')
    await user.click(await screen.findByRole('button', { name: /^长文档/ }))
    const group = within(await screen.findByRole('group', { name: '推荐配置' }))
    await waitFor(() => expect(group.getAllByText('131,072 token').length).toBe(2))
    await user.click(group.getByRole('button', { name: /^省资源/ }))
    await user.click(button('自定义'))
    expect(await screen.findByRole('heading', { level: 1, name: '自定义部署' })).toBeTruthy()
    expect(screen.getByLabelText<HTMLInputElement>('仓库名').value).toBe('Qwen/Qwen3-8B')
    expect(screen.getByLabelText<HTMLInputElement>('显存预算').value).toBe('19Gi')
    expect(args()).toBe('--max-model-len=8192')
    expect(await screen.findByText(/和“长文档”不同的：上下文长度/)).toBeTruthy()
    await user.click(button('还原'))
    expect(args()).toBe('--max-model-len=131072')
  })
  it('放不下时说明差多少，给出同系列放得下的，也能照样自定义', async () => {
    openApp('zhang', '#/deploy?source=modelscope&model=Qwen%2FQwen3-235B-A22B')
    expect(await screen.findByText(/放不下：约需/)).toBeTruthy()
    expect(screen.getAllByRole('link', { name: '换成这个' }).map((a) => a.getAttribute('href'))).toContain('#/deploy?source=modelscope&model=Qwen%2FQwen3-235B-A22B-AWQ')
    expect(screen.getByText(/官方推荐$/)).toBeTruthy()
    expect(screen.getAllByRole('link', { name: '换成这个' })[1]?.getAttribute('href')).toBe('#/deploy?source=modelscope&model=Qwen%2FQwen3-8B')
    expect(screen.queryByRole('button', { name: '部署' })).toBeNull()
    await userEvent.setup().click(button('仍然自定义部署'))
    expect(await screen.findByLabelText<HTMLInputElement>('仓库名').then((x) => x.value)).toBe('Qwen/Qwen3-235B-A22B')
  })
  it('仓库带有自己的代码时提醒，用户勾选信任后才打开', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/deploy?source=modelscope&model=OpenBMB/MiniCPM4.1-8B')
    const trust = await screen.findByRole('checkbox', { name: /我信任这个仓库/ })
    expect(screen.getByText(/这个仓库带有自己的代码/)).toBeTruthy()
    const sent = () => server.calls.findLast((c) => c.path === '/deployments/preview')?.body as DeploymentInput | undefined
    await waitFor(() => expect(sent()?.name).toBe('minicpm4.1-8b'))
    expect(sent()?.spec.trustRemoteCode).toBeUndefined()
    await user.click(trust)
    await waitFor(() => expect(sent()?.spec.trustRemoteCode).toBe(true))
  })
  it('地址里没有模型时回到模型广场', async () => {
    openApp('zhang', '#/deploy')
    expect(await screen.findByRole('link', { name: '去模型广场选一个' })).toBeTruthy()
  })
})

describe('自定义表单', () => {
  const open = async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/deploy-new?source=modelscope&model=org%2Fprivate-x')
    await screen.findByRole('heading', { level: 1, name: '自定义部署' })
    await screen.findByLabelText('上下文长度')
    return user
  }
  it('表单和文本框双向同步，预设能换', async () => {
    const user = await open()
    await user.type(screen.getByLabelText('上下文长度'), '4096')
    expect(args()).toBe('--max-model-len=4096')
    await user.type(screen.getByRole('textbox', { name: '启动参数' }), '\n--max-num-seqs 7')
    expect(screen.getByLabelText<HTMLInputElement>('最大并发请求').value).toBe('7')
    await user.click(await screen.findByRole('button', { name: /^低延迟/ }))
    expect(args().split('\n')).toEqual(['--max-model-len=16384', '--max-num-seqs=16', '--performance-mode=interactivity'])
    await choose(user, screen.getByRole('combobox', { name: '性能侧重' }), '高吞吐')
    expect(args()).toContain('--performance-mode=throughput')
  })
  it('把现在的配置存为预设：说清存什么、不存什么；覆盖、删除、换引擎都能用', async () => {
    const user = await open()
    await user.type(screen.getByLabelText('上下文长度'), '6144')
    await user.type(screen.getByRole('textbox', { name: '启动参数' }), '\n--gpu-memory-utilization=0.8\n--mine=1')
    await user.click(button('把现在的配置存为预设'))
    let dialog = within(await screen.findByRole('dialog', { name: '存为预设' }))
    expect(dialog.getByText('上下文长度：6144')).toBeTruthy()
    expect(dialog.getByText(/不会存的：显存占比、--mine/)).toBeTruthy()
    await user.type(dialog.getByLabelText('标题'), '客服')
    await user.type(dialog.getByLabelText(/^名字/), 'general')
    expect(dialog.getByText(/是内置预设/)).toBeTruthy()
    expect(dialog.getByRole<HTMLButtonElement>('button', { name: '覆盖' }).disabled).toBe(true)
    await user.clear(dialog.getByLabelText(/^名字/))
    await user.type(dialog.getByLabelText(/^名字/), 'support')
    await user.click(dialog.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(server.mock.state.presets).toMatchObject([{ name: 'support', title: '客服', project: 'default', values: { context_length: '6144' }, concurrency: 4 }]))
    expect((await screen.findByRole('button', { name: /^客服/ })).getAttribute('aria-pressed')).toBe('true')

    // 改了再存，默认覆盖它
    await user.clear(screen.getByLabelText('上下文长度'))
    await user.type(screen.getByLabelText('上下文长度'), '12288')
    await user.click(button('把现在的配置存为预设'))
    dialog = within(await screen.findByRole('dialog', { name: '存为预设' }))
    expect(dialog.getByText(/会覆盖已有的预设“客服”/)).toBeTruthy()
    await user.click(dialog.getByRole('button', { name: '覆盖' }))
    await waitFor(() => expect(server.mock.state.presets).toMatchObject([{ version: 2, values: { context_length: '12288' } }]))

    await user.click(await screen.findByRole('button', { name: '删除“客服”' }))
    await user.click(within(await screen.findByRole('alertdialog')).getByRole('button', { name: '删除' }))
    await waitFor(() => expect(server.mock.state.presets).toEqual([]))
    expect(args()).toContain('--max-model-len=12288') // 填好的内容还在
  })
  it('共享一张卡时不显示显存占比；换引擎时换参数名并说明；没有 params 的引擎只有文本框', async () => {
    const user = await open()
    expect(screen.getByLabelText('显存占比')).toBeTruthy()
    await user.click(button('和其他副本共享一张卡'))
    expect(screen.queryByLabelText('显存占比')).toBeNull()
    await user.click(await screen.findByRole('button', { name: /^低延迟/ }))
    await user.click(button(/^SGLang/))
    await waitFor(() => expect(args().split('\n')).toEqual(['--context-length=16384', '--max-running-requests=16']))
    expect(screen.getByText(/性能侧重没有带过来/)).toBeTruthy()
    await user.click(button(/^自定义你自己的镜像/))
    await waitFor(() => expect(screen.queryByLabelText('上下文长度')).toBeNull())
    expect(screen.getByRole('textbox', { name: '启动参数' })).toBeTruthy()
  })
})

describe('复制部署', () => {
  it('从列表复制：名字不重复，其余照旧，能以权重 0 加进原来的服务', async () => {
    const user = userEvent.setup()
    const from = server.mock.state.deployments.find((d) => d.name === 'qwen4-35b-a3b')
    if (from) from.spec.settings = { httpsProxy: 'http://proxy:1' }
    openApp('zhang', '#/deployments')
    await rowAction(user, 'qwen4-35b-a3b', '复制')
    expect(await screen.findByRole('heading', { level: 1, name: '复制 qwen4-35b-a3b' })).toBeTruthy()
    expect(screen.getByLabelText<HTMLInputElement>('部署名').value).toBe('qwen4-35b-a3b-2')
    await user.click(screen.getByRole('checkbox', { name: /也加进服务 qwen4，/ }))
    await user.clear(screen.getByLabelText(/^服务名/))
    await user.click(button('创建部署'))
    await waitFor(() => expect(location.hash).toBe('#/deployments/qwen4-35b-a3b-2'))
    const made = server.mock.state.deployments.find((d) => d.name === 'qwen4-35b-a3b-2')
    expect(made?.spec.settings).toEqual({ httpsProxy: 'http://proxy:1' }) // 表单没有的字段也带过来
    expect(made?.spec.args).toEqual(from?.spec.args)
    expect(writes().map((c) => [c.method, c.path])).toEqual([['POST', '/deployments'], ['PUT', '/services/qwen4']])
    expect(server.mock.state.services.find((s) => s.name === 'qwen4')?.spec.targets).toContainEqual({ deployment: 'qwen4-35b-a3b-2', weight: 0 })
  })
  it('从旧修订复制，用的是那份修订的配置', async () => {
    openApp('zhang', '#/deployments/glm-5.3-flash/revisions')
    await userEvent.setup().click((await panel('修订记录')).getByRole('link', { name: '复制成新部署' }))
    await screen.findByRole('heading', { level: 1, name: '复制 glm-5.3-flash' })
    expect(args()).toBe('--max-model-len=16384')
  })
})

it('已缓存和导入的模型有“部署”按钮，来源和版本带过去', async () => {
  openApp('zhang', '#/models')
  const line = (await screen.findByRole('link', { name: 'corp/finance-llm' })).closest('tr') as HTMLElement
  expect(within(line).getByRole('link', { name: '部署' }).getAttribute('href')).toBe('#/deploy?source=imported&model=corp%2Ffinance-llm&revision=v3')
  location.hash = '#/models/m8'
  expect(await screen.findByRole('link', { name: '部署' })).toBeTruthy()
})

it('刚就绪的部署给出体验、调用代码、新建密钥；有请求以后不再显示', async () => {
  const user = userEvent.setup()
  const d = server.mock.state.deployments.find((x) => x.name === 'qwen4-35b-a3b')
  const s = server.mock.state.services.find((x) => x.name === 'qwen4')
  Object.assign(d ?? {}, { revision: 1, createdAt: new Date().toISOString() })
  Object.assign(s ?? {}, { requestsPerMinute: 0 })
  openApp('admin', '#/deployments/qwen4-35b-a3b')
  expect(await screen.findByRole('heading', { name: '已就绪，可以调用了' })).toBeTruthy()
  expect(screen.getByRole('link', { name: '去体验' }).getAttribute('href')).toBe('#/playground?service=qwen4')
  expect(screen.getByRole('link', { name: '新建密钥' }).getAttribute('href')).toBe('#/keys')
  await user.click(button('调用代码'))
  expect((await screen.findByRole('dialog')).textContent).toContain('chat/completions')
  await user.keyboard('{Escape}')
  Object.assign(s ?? {}, { requestsPerMinute: 12 })
  location.hash = '#/overview'
  await screen.findByRole('heading', { level: 1, name: /件事/ })
  location.hash = '#/deployments/qwen4-35b-a3b'
  await screen.findByRole('heading', { level: 1, name: /qwen4-35b-a3b/ })
  await waitFor(() => expect(screen.queryByRole('heading', { name: '已就绪，可以调用了' })).toBeNull())
})

describe('自动调优', () => {
  it('先看计划、去掉不想试的，开始后看进度，停止后结果还在', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/deployments/qwen4-35b-a3b/capacity')
    await user.click((await panel('自动调优')).getByRole('button', { name: '自动调优' }))
    const box = within(await screen.findByRole('dialog', { name: '自动调优 qwen4-35b-a3b' }))
    expect(await box.findByText('36 分钟')).toBeTruthy()
    expect(box.getByText(/占用 gpu-02 上的 2 张卡/)).toBeTruthy()
    await user.click(box.getByRole('checkbox', { name: '最大并发请求 16' }))
    expect(box.getByText('27 分钟')).toBeTruthy()
    await user.click(box.getByRole('button', { name: '开始' }))
    await waitFor(() => expect(location.hash).toMatch(/^#\/tune\/t/))
    const sent = writes().map((c) => c.body as { candidates?: { title: string }[] }).find((b) => b.candidates)
    expect(sent?.candidates?.map((c) => c.title)).toEqual(['现在的配置', '最大并发请求 256', '单批 token 数 16384'])
    expect(await screen.findByText('第 1 组，共 3 组：现在的配置')).toBeTruthy()
    await user.click(button('停止'))
    await user.click((await confirmBox('停止调优？')).getByRole('button', { name: '停止' }))
    expect((await screen.findAllByText('没有试')).length).toBe(3)
  })
  it('看各组对比，把推荐的一组用上；部署又改过时说明原因', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/tune/t1')
    expect(await screen.findByRole('heading', { name: /推荐“单批 token 数 16384”，吞吐比现在多 18%/ })).toBeTruthy()
    expect(screen.getByText('启动失败：显存不足。CUDA out of memory')).toBeTruthy()
    expect(screen.getByText('+18%')).toBeTruthy()
    const use = async () => {
      await user.click(await screen.findByRole('button', { name: '用这组' })) // 只有测出结果、又不是现在的配置才有
      await user.click((await confirmBox('把“单批 token 数 16384”用到 qwen4-35b-a3b 上？')).getByRole('button', { name: '用这组' }))
    }
    await use()
    await waitFor(() => expect(location.hash).toBe('#/deployments/qwen4-35b-a3b'))
    expect(server.mock.state.deployments.find((d) => d.name === 'qwen4-35b-a3b')?.spec.args).toContain('--max-num-batched-tokens=16384')
    location.hash = '#/tune/t1'
    await use()
    expect(await screen.findByText(/在调优之后又改过/)).toBeTruthy()
  })
  it('没有空闲的卡时说明原因，不能开始；只读用户不能调优', async () => {
    const user = userEvent.setup()
    const d = server.mock.state.deployments.find((x) => x.name === 'qwen4-35b-a3b')
    if (d) d.state = 'waiting'
    const { unmount } = openApp('zhang', '#/deployments/qwen4-35b-a3b/capacity')
    await user.click((await panel('自动调优')).getByRole('button', { name: '自动调优' }))
    const box = within(await screen.findByRole('dialog', { name: '自动调优 qwen4-35b-a3b' }))
    expect(await box.findByText(/现在不能开始/)).toBeTruthy()
    expect(box.getByRole<HTMLButtonElement>('button', { name: '开始' }).disabled).toBe(true)
    unmount()
    openApp('viewer', '#/deployments/qwen4-35b-a3b/capacity')
    expect((await panel('自动调优')).getByRole<HTMLButtonElement>('button', { name: '自动调优' }).disabled).toBe(true)
  })
})
