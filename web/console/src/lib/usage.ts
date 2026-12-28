// SPDX-License-Identifier: Apache-2.0
import type { UsageRow } from '../api/types.ts'

export interface UsageTotal {
  id: string
  name: string
  requests: number
  inputTokens: number
  outputTokens: number
  images: number
  errors: number
}

/** 用的是哪个密钥；体验页的请求没有密钥，写上是谁。 */
export const callerName = (row: { keyName?: string; user?: string }): string => [row.keyName, row.user].filter(Boolean).join(' · ')

/** 把按时间分的行汇总到密钥或服务，请求多的排前面。延迟分位数不能相加，所以不汇总。 */
export function totalsBy(rows: readonly UsageRow[], by: 'key' | 'service' | 'project'): UsageTotal[] {
  const out = new Map<string, UsageTotal>()
  for (const row of rows) {
    const id = (by === 'key' ? (row.key ?? row.keyName) : row[by]) ?? ''
    const name = (by === 'key' ? (callerName(row) || row.key) : row[by]) || '未知'
    const total = out.get(id) ?? { id, name, requests: 0, inputTokens: 0, outputTokens: 0, images: 0, errors: 0 }
    total.requests += row.requests
    total.inputTokens += row.inputTokens
    total.outputTokens += row.outputTokens
    total.images += row.images ?? 0
    total.errors += row.errors
    out.set(id, total)
  }
  return [...out.values()].sort((a, b) => b.requests - a.requests)
}

export function byTime(rows: readonly UsageRow[], pick: (row: UsageRow) => number): [number, number][] {
  const out = new Map<number, number>()
  for (const row of rows) {
    const at = Date.parse(row.time) / 1000
    out.set(at, (out.get(at) ?? 0) + pick(row))
  }
  return [...out].sort((a, b) => a[0] - b[0])
}
