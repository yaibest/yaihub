// SPDX-License-Identifier: Apache-2.0
// 启动参数的编辑：只按形状处理，不认识任何具体的引擎参数名。
import type { DeploymentSpec, Suggestion } from '../api/types.ts'
import { devicesPerReplica } from './layout.ts'

export const flagOf = (arg: string) => arg.trim().split(/[=\s]/, 1)[0] ?? ''

/** 去掉某个参数，兼容 --a=1、"--a 1" 和拆成两项的 --a、1 三种写法。 */
export function removeArg(args: readonly string[], flag: string): string[] {
  const out: string[] = []
  for (let i = 0; i < args.length; i++) {
    const arg = args[i] ?? ''
    if (flagOf(arg) !== flag) {
      out.push(arg)
      continue
    }
    const next = args[i + 1]
    if (arg.trim() === flag && next !== undefined && !next.trim().startsWith('-')) i++
  }
  return out
}

export function applySuggestion(spec: DeploymentSpec, suggestion: Suggestion): DeploymentSpec {
  let args = [...(spec.args ?? [])]
  for (const arg of suggestion.removeArgs ?? []) args = removeArg(args, flagOf(arg))
  for (const arg of suggestion.setArgs ?? []) args = [...removeArg(args, flagOf(arg)), arg]
  const next: DeploymentSpec = { ...spec, args }
  const factor = suggestion.devicesFactor ?? 1
  if (factor > 1) {
    const { devices, ...rest } = spec.resources ?? {}
    next.resources = { ...rest, layout: { ...rest.layout, tp: (rest.layout?.tp ?? devices ?? 1) * factor } }
  }
  return next
}

/** 一键重试前告诉用户具体会改什么。 */
export function suggestionChanges(spec: DeploymentSpec, suggestion: Suggestion): string[] {
  const current = spec.args ?? []
  const find = (flag: string) => current.find((arg) => flagOf(arg) === flag)
  const out: string[] = []
  for (const arg of suggestion.removeArgs ?? []) {
    const old = find(flagOf(arg))
    if (old) out.push(`去掉 ${old}`)
  }
  for (const arg of suggestion.setArgs ?? []) {
    const old = find(flagOf(arg))
    out.push(old ? `${old} 改为 ${arg}` : `增加 ${arg}`)
  }
  if ((suggestion.devicesFactor ?? 1) > 1) {
    const before = devicesPerReplica(spec.resources)
    out.push(`每副本 ${before} 张卡改为 ${devicesPerReplica(applySuggestion(spec, suggestion).resources)} 张卡`)
  }
  return out
}
