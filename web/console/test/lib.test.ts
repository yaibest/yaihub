// SPDX-License-Identifier: Apache-2.0
import { describe, expect, it } from 'vitest'
import { createState } from '../mock/data.ts'
import { buildUrl } from '../src/api/client.ts'
import { logProtocols } from '../src/api/logs.ts'
import { SseParser } from '../src/api/sse.ts'
import { applySuggestion, removeArg, suggestionChanges } from '../src/lib/args.ts'
import { defaultName, EMPTY_FORM, fromDeployment, NAME_RULE, toInput } from '../src/lib/deploymentForm.ts'
import { readYamlField, setYamlFields } from '../src/lib/engineYaml.ts'
import { axis, bytes, duration } from '../src/lib/format.ts'
import { shrunk } from '../src/lib/image.ts'
import { crossNodeHint, devicesPerReplica, layoutText, memberCount } from '../src/lib/layout.ts'
import { can, needText, type Permission } from '../src/lib/permissions.ts'
import { href, objectHref, parseHash } from '../src/lib/router.ts'
import { compact, toPairs } from '../src/lib/text.ts'
import { byService, sumUsage, usageName } from '../src/lib/usage.ts'
import { niceMax } from '../src/ui/chart.tsx'
import { shares } from '../src/pages/Services.tsx'
import { headline } from '../src/pages/Overview.tsx'
import { fromEnvForm, toEnvForm } from '../src/ui/EnvSettingsForm.tsx'

it('图片长边超过 2048 才缩小，保持比例', () => {
  expect([shrunk(640, 480), shrunk(4096, 1024), shrunk(3000, 6000), shrunk(10000, 1)]).toEqual([[640, 480], [2048, 512], [1024, 2048], [2048, 1]])
})

describe('并行布局的卡数', () => {
  it.each([
    [undefined, 1],
    [{}, 1],
    [{ devices: 4 }, 4],
    [{ layout: { tp: 4 } }, 4],
    [{ layout: { tp: 4, pp: 2 } }, 8],
    [{ layout: { tp: 2, pp: 2, dp: 2 } }, 8],
    [{ layout: { tp: 2, dp: 4, ep: true } }, 8],
    [{ devices: 8, layout: { tp: 2 } }, 2],
    [{ devices: 2, layout: { pp: 2 } }, 4],
  ])('%j 需要 %i 张', (resources, want) => expect(devicesPerReplica(resources)).toBe(want))
  it.each([
    [{ tp: 8 }, 8, 1], [{ tp: 8, pp: 2 }, 0, 1], [{ tp: 8, pp: 2 }, 8, 2], [{ tp: 4, pp: 4 }, 8, 2], [{ tp: 4, pp: 3 }, 8, 3], [{ tp: 2, dp: 12 }, 8, 3], [{ tp: 16 }, 8, 0],
  ])('%j 在每台 %i 张卡时由 %i 个成员组成', (layout, largest, want) => expect(memberCount({ layout }, largest)).toBe(want))
  it('跨节点的提示', () => {
    expect(crossNodeHint({ layout: { tp: 8 } }, 8)).toBeNull()
    expect(crossNodeHint({ layout: { tp: 8, pp: 2 } }, 8)).toContain('2 个成员')
    expect(crossNodeHint({ layout: { tp: 16 } }, 8)).toContain('减小 tp')
  })
  it('文字说明', () => expect(layoutText({ layout: { tp: 4, pp: 2 } })).toBe('8 张卡（tp 4 × pp 2）'))
})

describe('权限', () => {
  it.each([
    ['viewer', 'deployment.write', false], ['viewer', 'node.check', true], ['operator', 'deployment.write', true], ['operator', 'node.operate', true],
    ['operator', 'node.remove', false], ['operator', 'node.add', false], ['operator', 'key.write', false], ['user', 'platform.read', false], ['viewer', 'platform.read', true], ['user', 'key.read', false], ['viewer', 'key.read', true], ['operator', 'node.settings', false], ['operator', 'secret.write', false], ['operator', 'settings.write', false], ['operator', 'user.manage', false],
    ['admin', 'node.remove', true], ['admin', 'user.manage', true],
  ] as const)('%s 能否 %s：%s', (role, permission, want) => expect(can({ role }, permission)).toBe(want))
  it('项目管理员只在自己的项目里多出管成员和密钥的权限', () => {
    const pam = { role: 'user', adminProjects: ['speech'] } as const
    const who = { ...pam, adminProjects: [...pam.adminProjects] }
    expect(['key.write', 'member.write', 'project.read', 'deployment.write', 'platform.read', 'project.write'].map((p) => can(who, p as Permission))).toEqual([true, true, true, false, false, false])
    expect([can(who, 'key.write', 'speech'), can(who, 'key.write', 'default'), can({ role: 'admin' }, 'key.write', 'default')]).toEqual([true, false, true])
    expect(needText('member.write')).toContain('项目管理员')
  })
})

describe('SSE 解析', () => {
  const text = ': 心跳\r\nid: 7\r\nevent: change\r\ndata: 第一行\r\ndata: 第二行\r\n\r\ndata: {"a":1}\n\n'
  it('任意位置分块结果都一样', () => {
    const whole = new SseParser().push(text)
    expect(whole).toEqual([{ event: 'change', data: '第一行\n第二行', id: '7' }, { event: 'message', data: '{"a":1}', id: '7' }])
    for (let size = 1; size < 12; size++) {
      const parser = new SseParser()
      const out = []
      for (let i = 0; i < text.length; i += size) out.push(...parser.push(text.slice(i, i + size)))
      expect(out).toEqual(whole)
    }
  })
  it('没有收完的消息不提前给出', () => {
    const parser = new SseParser()
    expect(parser.push('data: x\n')).toEqual([])
    expect(parser.push('\n')).toHaveLength(1)
  })
})

describe('按建议修改参数', () => {
  const spec = { model: { source: 'local', id: '/m' }, engine: 'vllm', engineVersion: 'v1', args: ['--a=1', '--len', '100', '--on', '--b 2'], resources: { layout: { tp: 2, pp: 2 } } } as const
  const copy = { ...spec, args: [...spec.args] }
  it('兼容三种写法', () => {
    expect(removeArg(copy.args, '--len')).toEqual(['--a=1', '--on', '--b 2'])
    expect(removeArg(copy.args, '--on')).toEqual(['--a=1', '--len', '100', '--b 2'])
    expect(removeArg(copy.args, '--b')).toEqual(['--a=1', '--len', '100', '--on'])
    expect(removeArg(['--lens=1'], '--len')).toEqual(['--lens=1'])
  })
  it('替换、删除、加卡', () => {
    const suggestion = { label: 'x', setArgs: ['--len=50'], removeArgs: ['--on'], devicesFactor: 2 }
    const next = applySuggestion(copy, suggestion)
    expect(next.args).toEqual(['--a=1', '--b 2', '--len=50'])
    expect(devicesPerReplica(next.resources)).toBe(8)
    expect(suggestionChanges(copy, suggestion)).toEqual(['去掉 --on', '--len 改为 --len=50', '每副本 4 张卡改为 8 张卡'])
    expect(copy.args).toHaveLength(5)
  })
})

describe('部署表单', () => {
  it('读入再提交，配置不变', () => {
    for (const d of createState().deployments) {
      const input = toInput(fromDeployment(d), d)
      expect(input.version).toBe(d.version)
      expect(input.spec).toEqual(compact(d.spec))
    }
  })
  it('保留表单里没有的字段', () => {
    const [d] = createState().deployments
    if (!d) throw new Error('没有数据')
    d.spec.settings = { httpProxy: 'http://p' }
    d.spec.placement = { spreadLabel: 'rack', groupLabel: 'switch' }
    expect(toInput(fromDeployment(d), d).spec.settings).toEqual({ httpProxy: 'http://p' })
    expect(toInput(fromDeployment(d), d).spec.placement).toEqual({ spreadLabel: 'rack', groupLabel: 'switch' })
    expect(toInput(fromDeployment(d), d)).toMatchObject({ project: 'default', priority: 10, warmStandby: 0 })
  })
  it('副本数 0 和热备 0 不会丢', () => {
    const input = toInput({ ...EMPTY_FORM, replicas: '0', standbyCaches: '0' })
    expect(input.replicas).toBe(0)
    expect(input.spec.standbyCaches).toBe(0)
  })
  it('额外显存只随显存预算提交，0 不会丢', () => {
    const form = { ...EMPTY_FORM, memoryBudget: '6Gi', memoryOverhead: '0' }
    expect(toInput({ ...form, shared: true }).spec.resources).toMatchObject({ memoryBudget: '6Gi', memoryOverhead: '0' })
    expect(toInput({ ...form, shared: false }).spec.resources).not.toHaveProperty('memoryOverhead')
  })
  it('默认名字合法', () => {
    expect(defaultName('Qwen/Qwen3_32B Chat')).toBe('qwen3-32b-chat')
    expect(NAME_RULE.test(defaultName('a/--x--'))).toBe(true)
  })
})

describe('其他', () => {
  it('路由段可以含斜线', () => {
    expect(parseHash(href('models', 'a/b'))).toMatchObject({ page: 'models', args: ['a/b'] })
    expect(parseHash('#/playground?service=qwen4').query.get('service')).toBe('qwen4')
    expect(objectHref('node/gpu-01')).toBe('#/nodes/gpu-01')
    expect(objectHref('service/a b')).toBe('#/services?q=a%20b')
  })
  it('拼地址', () => expect(buildUrl('/nodes/{name}', { name: 'a/b' }, { x: undefined, y: 1 })).toBe('/api/v1/nodes/a%2Fb?y=1'))
  it('日志子协议', () => expect(logProtocols('t')).toEqual(['yaihub', 'bearer.t']))
  it('键值文本里值可以有等号', () => expect(toPairs('a=b=c\n坏行\n x = y ')).toEqual({ a: 'b=c', x: 'y' }))
  it('格式', () => {
    expect(bytes(71e9)).toBe('71 GB')
    expect(duration(100)).toBe('1 分 40 秒')
  })
  it('分流百分比', () => {
    expect(shares([90, 10])).toEqual([90, 10])
    expect(shares([0, 0])).toEqual([0, 0])
  })
  it('总览标题写结论', () => {
    expect(headline({ attention: [{ level: 'warn', object: 'x', title: '', message: '' }], nodes: { online: 1 }, replicasWanted: 1 })).toBe('1 件事需要处理')
    expect(headline({ attention: [], nodes: {}, replicasWanted: 0 })).toBe('先添加一台节点')
    expect(headline({ attention: [], nodes: { online: 1 }, replicasWanted: 1 })).toBe('一切正常')
  })
  it('坐标轴上限不小于数据', () => {
    for (const v of [0.3, 1, 7, 93, 1234]) expect(niceMax(v).max).toBeGreaterThanOrEqual(v)
    expect(niceMax(0).max).toBe(1)
  })
  it('用量相加，没有的列算 0；请求多的服务排前面', () => {
    const row = { time: '2026-01-01T00:00:00Z', service: 's', requests: 2, inputTokens: 3, outputTokens: 4, images: 5, errors: 1 }
    expect(sumUsage([row, { ...row, cachedTokens: 2 }])).toEqual({ requests: 4, inputTokens: 6, cachedTokens: 2, outputTokens: 8, reasoningTokens: 0, images: 10, cost: 0, errors: 2, rejected: 0 })
    expect(byService([row, { ...row, service: 'busy', requests: 9 }, row]).map((s) => [s.name, s.rows.length])).toEqual([['busy', 1], ['s', 2]])
  })
  it('汇总表里空的那一行写明是什么', () => {
    const row = { time: '2026-01-01T00:00:00Z', requests: 1, inputTokens: 1, outputTokens: 1, errors: 0 }
    expect((['key', 'service', 'project', 'user', 'target', 'endUser'] as const).map((by) => usageName(row, by))).toEqual(['未知', '未知', '未知', '应用密钥，不算在个人头上', '没有转给部署', '请求里没有写'])
    expect(usageName({ ...row, others: true }, 'endUser')).toContain('1 万个')
    expect(usageName({ ...row, keyName: '控制台体验', user: 'lin' }, 'key')).toBe('控制台体验 · lin')
  })
  it('环境配置读入再提交不变', () => {
    const { env } = createState().settings
    expect(fromEnvForm(toEnvForm(env))).toEqual(env)
    const more = { commInterface: 'ib0', rdma: { enabled: false, devices: ['mlx5_0'], gidIndex: 0 }, commTestImage: 'x/y:1' }
    expect(fromEnvForm(toEnvForm(more))).toEqual(more)
  })
  it('复制引擎版本时保留注释', () => {
    const next = setYamlFields('kind: EngineVersion\nname: v1\nimage: a:v1   # 只改这行\nargs:\n  - --x={{port}}\n', { name: 'v2', image: 'a:v2' })
    expect(readYamlField(next, 'image')).toBe('a:v2')
    expect(next).toContain('# 只改这行')
    expect(next).toContain('{{port}}')
  })
})

it('坐标轴刻度不超过刻度区', () => {
  expect(axis(1500)).toBe('1,500')
  expect(axis(6_000_000)).toBe('600万')
})
