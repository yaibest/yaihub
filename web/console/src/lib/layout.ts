// SPDX-License-Identifier: Apache-2.0
import type { Schemas } from '../api/types.ts'

type Resources = Schemas['Resources']

const atLeastOne = (value: number | undefined) => Math.max(1, Math.floor(value || 1))

/**
 * 每个副本需要的卡数：张量 × 流水线 × 数据并行。专家并行不额外占卡，它使用 tp × dp 的卡。
 * devices 等价于 layout.tp（OpenAPI Resources.devices）。
 */
export function devicesPerReplica(resources: Resources | undefined): number {
  const layout = resources?.layout
  return atLeastOne(layout?.tp ?? resources?.devices) * atLeastOne(layout?.pp) * atLeastOne(layout?.dp)
}

/**
 * 单台节点放不下时，副本由几个成员组成；放得下时是 1，怎么分都放不下时是 0。
 * 一个张量并行组必须在同一台节点上，每个成员分到的组数相同。实际放置以预览为准。
 */
export function memberCount(resources: Resources | undefined, largestNode: number): number {
  if (resources?.layout?.nodes) return resources.layout.nodes
  if (largestNode === 0 || devicesPerReplica(resources) <= largestNode) return 1
  const layout = resources?.layout
  const perGroup = atLeastOne(layout?.tp ?? resources?.devices)
  const groups = atLeastOne(layout?.pp) * atLeastOne(layout?.dp)
  for (let members = 2; members <= groups; members++) {
    if (groups % members === 0 && (groups / members) * perGroup <= largestNode) return members
  }
  return 0
}

export function crossNodeHint(resources: Resources | undefined, largestNode: number): string | null {
  const members = memberCount(resources, largestNode)
  if (members === 1) return null
  if (resources?.layout?.nodes) {
    const each = devicesPerReplica(resources) / members
    return Number.isInteger(each) ? `每个副本固定分到 ${members} 台节点，每台 ${each} 张卡，一起启动、一起停止。` : `每副本 ${devicesPerReplica(resources)} 张卡，不能平均分到 ${members} 台机器。`
  }
  const need = `每副本需要 ${devicesPerReplica(resources)} 张卡，超过单台节点最多的 ${largestNode} 张。`
  return members
    ? `${need}每个副本预计由 ${members} 个成员组成，分布在 ${members} 台节点上，一起启动、一起停止。`
    : `${need}一个张量并行组（tp）必须放在同一台节点上，请减小 tp，用 pp 或 dp 分到多台节点。`
}

export function layoutText(resources: Resources | undefined): string {
  if (resources?.memoryBudget) return `共享一张卡（${resources.memoryBudget}）`
  const layout = resources?.layout
  const parts = [
    ['tp', layout?.tp ?? resources?.devices ?? 1],
    ['pp', layout?.pp ?? 1],
    ['dp', layout?.dp ?? 1],
  ].filter(([, value]) => Number(value) > 1)
  const text = parts.map(([key, value]) => `${key} ${value}`).join(' × ')
  return `${devicesPerReplica(resources)} 张卡${text ? `（${text}${layout?.ep ? '，专家并行' : ''}）` : ''}`
}
