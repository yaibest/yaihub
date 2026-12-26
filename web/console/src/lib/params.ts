// SPDX-License-Identifier: Apache-2.0
// 参数表单：按引擎版本声明的 params 读写启动参数。这里不出现任何引擎的参数名。
import type { EngineParam, EngineVersion, Preset } from '../api/types.ts'
import { flagOf, removeArg } from './args.ts'

/** 平台认识的几个用途，引擎没有这个字段时用来说明跳过了什么。 */
const KEY_TITLES: Record<string, string> = { context_length: '上下文长度', max_concurrency: '最大并发请求', performance_mode: '性能侧重' }
export const keyTitle = (key: string): string => KEY_TITLES[key] ?? key

type Spec = Pick<EngineVersion['spec'], 'params' | 'aliases' | 'memory_budget_args'>

/** 同一个参数的各种写法。 */
const names = (spec: Spec, flag: string): string[] => [flag, ...(spec.aliases?.[flag] ?? [])]

/** 引擎实际用到的值：重复时以最后一个为准；只有参数名时是空字符串，没写时是 undefined。 */
function raw(spec: Spec, args: readonly string[], flag: string): string | undefined {
  const own = names(spec, flag)
  let found: string | undefined
  for (let i = 0; i < args.length; i++) {
    const arg = (args[i] ?? '').trim()
    const name = flagOf(arg)
    if (!own.includes(name)) continue
    const rest = arg.slice(name.length).replace(/^[=\s]+/, '').trim()
    const next = args[i + 1]?.trim()
    found = rest || (arg === name && next !== undefined && !next.startsWith('-') ? next : '')
  }
  return found
}

/** 表单里显示的值。没写时是空，表示用引擎的默认值；bool 是 true 或 false。 */
export function readParam(spec: Spec, args: readonly string[], p: EngineParam): string {
  const value = raw(spec, args, p.flag)
  if (value === undefined) return ''
  if (p.type === 'bool') return String((value !== 'false') !== Boolean(p.inverted))
  if (p.type === 'enum') return p.options?.find((o) => (o.value ?? o.key) === value)?.key ?? value
  return value
}

/** 改一个参数，留在原来的位置；value 为空时去掉它。 */
export function writeParam(spec: Spec, args: readonly string[], p: EngineParam, value: string): string[] {
  const own = names(spec, p.flag)
  const at = args.findIndex((a) => own.includes(flagOf(a)))
  const before = own.reduce<string[]>((rest, name) => removeArg(rest, name), args.slice(0, Math.max(0, at)))
  const after = own.reduce<string[]>((rest, name) => removeArg(rest, name), args.slice(Math.max(0, at)))
  let line: string | undefined
  if (p.type === 'bool') line = value && (value === 'true') !== Boolean(p.inverted) ? p.flag : undefined
  else if (value.trim()) line = `${p.flag}=${p.type === 'enum' ? (p.options?.find((o) => o.key === value)?.value ?? value) : value.trim()}`
  const add = line === undefined ? [] : [line]
  return at < 0 ? [...after, ...add] : [...before, ...add, ...after]
}

/** 由显存预算换算的参数，共享一张卡时不用填。 */
export const fromBudget = (spec: Spec, p: EngineParam): boolean =>
  (spec.memory_budget_args ?? []).some((a) => names(spec, p.flag).includes(flagOf(a)))

/** 值超出建议范围时的说明。只提示，不拦截。 */
export function rangeHint(p: EngineParam, value: string): string | undefined {
  const n = Number(value)
  if (!value || Number.isNaN(n)) return undefined
  if (typeof p.min === 'number' && n < p.min) return `一般不小于 ${p.min}`
  if (typeof p.max === 'number' && n > p.max) return `一般不大于 ${p.max}`
  return undefined
}

/** 换引擎：表单里的值换成新引擎的参数名；换不过去的列在 lost 里，其余参数原样留在 kept 里。 */
export function switchEngine(from: Spec, to: Spec, args: readonly string[]): { args: string[]; lost: string[]; kept: string[] } {
  let rest = [...args]
  const carried: [EngineParam, string][] = []
  const lost: string[] = []
  for (const p of from.params ?? []) {
    const value = readParam(from, rest, p)
    if (!value) continue
    rest = writeParam(from, rest, p, '')
    const next = to.params?.find((x) => x.key === p.key)
    const known = next && (next.type !== 'enum' || next.options?.some((o) => o.key === value))
    if (next && known && next.portable !== false && p.portable !== false) carried.push([next, value])
    else lost.push(p.title)
  }
  const kept = rest.map(flagOf).filter((f) => f.startsWith('-'))
  return { args: carried.reduce((all, [p, value]) => writeParam(to, all, p, value), rest), lost, kept }
}

/** 填进一个预设。上一个预设填的、用户没改过的值先清掉；引擎没有的字段列在 skipped 里。 */
export function applyPreset(spec: Spec, args: readonly string[], preset: Preset, previous?: Preset): { args: string[]; skipped: string[] } {
  let out = [...args]
  for (const p of spec.params ?? []) {
    const old = previous?.values[p.key]
    if (old !== undefined && readParam(spec, out, p) === old) out = writeParam(spec, out, p, '')
    const value = preset.values[p.key]
    if (value !== undefined) out = writeParam(spec, out, p, value)
  }
  return { args: out, skipped: Object.keys(preset.values).filter((key) => !spec.params?.some((p) => p.key === key)) }
}

/** 和预设不一样的字段。 */
export const changedFrom = (spec: Spec, args: readonly string[], preset: Preset): EngineParam[] =>
  (spec.params ?? []).filter((p) => preset.values[p.key] !== undefined && readParam(spec, args, p) !== preset.values[p.key])

/** 在这个项目里能用的预设：内置的，和项目自己存的。 */
export const presetsFor = (presets: readonly Preset[], project: string): Preset[] => presets.filter((p) => !p.project || p.project === project)

/** 把现在的配置变成预设：只取换引擎也通用的字段，其余的名字列在 left 里。 */
export function toPreset(spec: Spec, args: readonly string[]): { values: Record<string, string>; left: string[] } {
  let rest = [...args]
  const values: Record<string, string> = {}
  const left: string[] = []
  for (const p of spec.params ?? []) {
    const value = readParam(spec, rest, p)
    if (!value) continue
    rest = writeParam(spec, rest, p, '')
    if (p.portable === false) left.push(p.title)
    else values[p.key] = value
  }
  return { values, left: [...left, ...rest.map(flagOf).filter((f) => f.startsWith('-'))] }
}
