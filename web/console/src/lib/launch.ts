// SPDX-License-Identifier: Apache-2.0
// 推荐页里“启动方式”的取舍：默认选哪一档、对照表怎么排、部署前还差什么确认。
import type { LaunchChange, Recommendation, RecommendOption } from '../api/types.ts'

export const pickOption = (r: Recommendation | undefined, tier?: RecommendOption['tier']): RecommendOption | undefined =>
  r?.options.find((o) => o.tier === tier) ?? r?.options.find((o) => o.tier === 'official') ?? r?.options.find((o) => o.tier === 'balanced') ?? r?.options[0]

export const CHANGE_LABEL: Record<LaunchChange['kind'], string> = { recomputed: '重新算', removed: '去掉', added: '加上', kept: '保留' }
const ORDER = Object.keys(CHANGE_LABEL) as LaunchChange['kind'][]

/** 和官方不同的排在前面，照抄的放最后。 */
export const sortChanges = (changes: readonly LaunchChange[]): LaunchChange[] =>
  changes.toSorted((a, b) => ORDER.indexOf(a.kind) - ORDER.indexOf(b.kind))

export const countChanges = (changes: readonly LaunchChange[]): string =>
  ORDER.toReversed().flatMap((kind) => {
    const n = changes.filter((c) => c.kind === kind).length
    return n ? [`${CHANGE_LABEL[kind]} ${n} 项`] : []
  }).join('，')

/** 部署前还要用户勾选的事；空表示可以部署。 */
export function unconfirmed(r: Recommendation | undefined, trusted: boolean, confirmed: readonly string[]): string | undefined {
  if (r?.trust?.length && !trusted) return '先勾选信任，才能部署。'
  if (r?.confirm?.some((x) => !confirmed.includes(x))) return '先勾选确认，才能部署。'
  return undefined
}
