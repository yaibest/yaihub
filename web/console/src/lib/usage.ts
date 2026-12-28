// SPDX-License-Identifier: Apache-2.0
import type { UsageGroup, UsageRow } from '../api/types.ts'
import { targetText } from './targets.ts'

const COLUMNS = ['requests', 'inputTokens', 'cachedTokens', 'outputTokens', 'reasoningTokens', 'images', 'cost', 'errors', 'rejected'] as const
export type UsageSum = Record<(typeof COLUMNS)[number], number>

/** 用的是哪个密钥；体验页的请求没有密钥，写上是谁。 */
export const callerName = (row: { keyName?: string; user?: string }): string => [row.keyName, row.user].filter(Boolean).join(' · ')

/** 各行相加。延迟分位数不能相加，所以没有。 */
export const sumUsage = (rows: readonly UsageRow[]): UsageSum =>
  Object.fromEntries(COLUMNS.map((c) => [c, rows.reduce((n, row) => n + (row[c] ?? 0), 0)])) as UsageSum

/** 按服务分开，请求多的排前面。 */
export const byService = (rows: readonly UsageRow[]): { name: string; rows: UsageRow[] }[] =>
  [...Map.groupBy(rows, (row) => row.service || '未知')].map(([name, own]) => ({ name, rows: own })).sort((a, b) => sumUsage(b.rows).requests - sumUsage(a.rows).requests)

/** 汇总表里一行的名称。空的也是一行，写明是什么。 */
export function usageName(row: UsageRow, by: UsageGroup): string {
  switch (by) {
    case 'key': return callerName(row) || row.key || '未知'
    case 'user': return row.user || '应用密钥，不算在个人头上'
    case 'target': return row.target ? targetText(row.target) : '没有转给部署'
    case 'endUser': return row.others ? '其他（一天里超过 1 万个以后的）' : row.endUser || '请求里没有写'
    default: return row[by] || '未知'
  }
}

export function byTime(rows: readonly UsageRow[], pick: (row: UsageRow) => number): [number, number][] {
  const out = new Map<number, number>()
  for (const row of rows) {
    const at = Date.parse(row.time) / 1000
    out.set(at, (out.get(at) ?? 0) + pick(row))
  }
  return [...out].sort((a, b) => a[0] - b[0])
}
