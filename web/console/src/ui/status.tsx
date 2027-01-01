// SPDX-License-Identifier: Apache-2.0
// 状态一律“图标 + 文字”，不只靠颜色。
import {
  CircleCheck, CirclePause, CircleX, Clock, Info, Pin, RefreshCw, TriangleAlert, WifiOff, type LucideIcon,
} from 'lucide-react'
import type { Benchmark, CacheEntry, Deployment, Device, ExternalProvider, Level, Node, NodeUpgrade, Replica, Service, TuningCandidate } from '../api/types.ts'

export type Tone = 'good' | 'warn' | 'serious' | 'critical' | 'muted'
export interface StatusInfo {
  tone: Tone
  icon: LucideIcon
  text: string
}

const s = (tone: Tone, icon: LucideIcon, text: string): StatusInfo => ({ tone, icon, text })

export const DEPLOYMENT_STATUS: Record<Deployment['state'], StatusInfo> = {
  running: s('good', CircleCheck, '运行中'),
  partial: s('warn', TriangleAlert, '部分可用'),
  starting: s('muted', Clock, '启动中'),
  updating: s('muted', RefreshCw, '更新中'),
  waiting: s('muted', Clock, '等待资源'),
  failed: s('critical', CircleX, '失败'),
  stopped: s('muted', CirclePause, '已停止'),
}
/** 停止要等手上的请求做完，这段时间带着说明。 */
export const deploymentStatus = (d: Deployment): StatusInfo => (d.stopped && d.message ? s('muted', CirclePause, '停止中') : DEPLOYMENT_STATUS[d.state])
export const REPLICA_STATUS: Record<Replica['state'], StatusInfo> = {
  waiting: s('muted', Clock, '等待资源'),
  starting: s('muted', Clock, '启动中'),
  running: s('good', CircleCheck, '运行中'),
  stalled: s('critical', CircleX, '卡死'),
  draining: s('muted', RefreshCw, '排空中'),
  stopping: s('muted', CirclePause, '停止中'),
  failed: s('critical', CircleX, '失败'),
  lost: s('serious', WifiOff, '失联'),
}
export const SERVICE_STATUS: Record<Service['state'], StatusInfo> = {
  available: s('good', CircleCheck, '可用'),
  partial: s('warn', TriangleAlert, '部分可用'),
  unavailable: s('critical', CircleX, '不可用'),
}
export const EXTERNAL_STATUS: Record<ExternalProvider['state'], StatusInfo> = {
  available: s('good', CircleCheck, '没发现问题'),
  exhausted: s('warn', TriangleAlert, '这个月用完了'),
  failing: s('warn', TriangleAlert, '最近一次请求失败'),
}
export const LEVEL_STATUS: Record<Level, StatusInfo> = {
  info: s('muted', Info, '信息'),
  good: s('good', CircleCheck, '正常'),
  warn: s('warn', TriangleAlert, '注意'),
  serious: s('serious', TriangleAlert, '严重'),
  critical: s('critical', CircleX, '紧急'),
}

export function nodeStatus(node: Node): StatusInfo {
  if (node.state === 'lost') return s('serious', WifiOff, '失联')
  if (node.state === 'maintenance') return s('muted', CirclePause, '维护中')
  if (node.draining) return s('muted', RefreshCw, node.drained ? '已排空' : '排空中')
  if (node.cordoned) return s('muted', CirclePause, '已封锁')
  return s('good', CircleCheck, '在线')
}
export function deviceStatus(device: Device): StatusInfo {
  if (device.missing) return s('critical', CircleX, '已检测不到')
  if (device.health === 'faulty' || device.manualFault) return s('critical', CircleX, '故障')
  if (device.health === 'degraded') return s('warn', TriangleAlert, '降级')
  return s('good', CircleCheck, '正常')
}
export function cacheStatus(cache: CacheEntry): StatusInfo {
  switch (cache.state) {
    case 'queued':
      return s('muted', Clock, '排队中')
    case 'downloading':
      return s('muted', RefreshCw, '下载中')
    case 'verifying':
      return s('muted', RefreshCw, '校验中')
    case 'cleaning':
      return s('muted', RefreshCw, '清理中')
    case 'corrupted':
      return s('critical', CircleX, '已损坏')
    case 'failed':
      return s('critical', CircleX, '下载失败')
    case 'complete':
      if (cache.use === 'used') return s('good', CircleCheck, '使用中')
      if (cache.use === 'standby') return s('muted', Info, '热备')
      if (cache.use === 'pinned' || cache.pinned) return s('muted', Pin, '固定')
      return s('muted', CirclePause, '未使用')
  }
}

export function StatusIcon({ info, size = 16 }: { info: StatusInfo; size?: number }) {
  const Icon = info.icon
  return <Icon size={size} strokeWidth={2.1} className={`tone-${info.tone}`} aria-hidden />
}
export function Status({ info }: { info: StatusInfo }) {
  return (
    <span className="status">
      <StatusIcon info={info} />
      {info.text}
    </span>
  )
}
export const STANDBY: StatusInfo = s('muted', Info, '温备')
export const BENCH_STATUS: Record<Benchmark['state'], StatusInfo> = {
  pending: s('muted', Clock, '排队中'),
  preparing: s('muted', Clock, '准备中'),
  running: s('muted', RefreshCw, '压测中'),
  succeeded: s('good', CircleCheck, '完成'),
  failed: s('critical', CircleX, '失败'),
  cancelled: s('muted', CirclePause, '已取消'),
}
export const TUNE_STATUS: Record<TuningCandidate['state'], StatusInfo> = {
  pending: s('muted', Clock, '等待'),
  starting: s('muted', RefreshCw, '启动中'),
  measuring: s('muted', RefreshCw, '压测中'),
  done: s('good', CircleCheck, '完成'),
  failed: s('critical', CircleX, '失败'),
  skipped: s('muted', CirclePause, '没有试'),
}
export const UPGRADE_STATUS: Record<NodeUpgrade['state'], StatusInfo> = {
  canary: s('muted', RefreshCw, '正在升级第一批'),
  waiting: s('warn', TriangleAlert, '等待确认'),
  rolling: s('muted', RefreshCw, '正在升级其余节点'),
  done: s('good', CircleCheck, '全部完成'),
  failed: s('critical', CircleX, '已停下：有节点升级失败'),
  cancelled: s('muted', CirclePause, '已取消'),
}
export const UPGRADE_NODE_STATUS: Record<NodeUpgrade['nodes'][number]['state'], StatusInfo> = {
  pending: s('muted', Clock, '等待'),
  running: s('muted', RefreshCw, '升级中'),
  done: s('good', CircleCheck, '已升级'),
  failed: s('critical', CircleX, '失败'),
  skipped: s('muted', CirclePause, '已跳过'),
}
/** 温备副本已就绪但不接请求，不能显示成“运行中”。 */
export const replicaStatus = (r: Replica): StatusInfo => (r.standby && r.state === 'running' ? STANDBY : REPLICA_STATUS[r.state])
export const NEAR_LIMIT: StatusInfo = s('warn', TriangleAlert, '接近上限')
export const OK = s('good', CircleCheck, '通过')
export const BAD = s('critical', CircleX, '未通过')
export const SKIPPED = s('muted', CirclePause, '已跳过')
export const WARN = s('warn', TriangleAlert, '注意')
export const NOTE = s('muted', Info, '说明')
export const DISABLED = s('muted', CirclePause, '已停用')
export const ENABLED = s('good', CircleCheck, '可用')
