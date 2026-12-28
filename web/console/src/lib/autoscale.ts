// SPDX-License-Identifier: Apache-2.0
// 自动扩缩的表单和接口之间的转换。
import type { Autoscale } from '../api/types.ts'

export type When = 'daily' | 'workdays' | 'weekend' | 'cron'
export const WHEN: Record<When, string> = { daily: '每天', workdays: '周一到周五', weekend: '周六和周日', cron: '自己写' }
const DAYS: Record<Exclude<When, 'cron'>, string> = { daily: '*', workdays: '1-5', weekend: '0,6' }

export interface ScheduleForm {
  when: When
  /** 时:分，when 是 cron 时不用。 */
  time: string
  cron: string
  min: string
}
export interface AutoscaleForm {
  on: boolean
  min: string
  max: string
  perReplica: string
  /** 百分数。 */
  target: string
  schedules: readonly ScheduleForm[]
}

export const NO_AUTOSCALE: AutoscaleForm = { on: false, min: '1', max: '', perReplica: '', target: '70', schedules: [] }
/** 交给接口表示关掉。 */
export const AUTOSCALE_OFF: Autoscale = { min: 0, max: 0 }
export const DEFAULT_TARGET = 0.7

function readSchedule(cron: string, min: number): ScheduleForm {
  const [minute = '', hour = '', day, month, week, more] = cron.trim().split(/\s+/)
  const when = (Object.keys(DAYS) as (keyof typeof DAYS)[]).find((k) => DAYS[k] === week)
  const plain = when && day === '*' && month === '*' && more === undefined && /^\d{1,2}$/.test(minute) && /^\d{1,2}$/.test(hour)
  return plain
    ? { when, time: `${hour.padStart(2, '0')}:${minute.padStart(2, '0')}`, cron: '', min: String(min) }
    : { when: 'cron', time: '', cron, min: String(min) }
}

const cronOf = (s: ScheduleForm): string => {
  if (s.when === 'cron') return s.cron.trim()
  const [hour, minute] = s.time.split(':')
  return `${Number(minute)} ${Number(hour)} * * ${DAYS[s.when]}`
}

/** 时间表的一条，例如“周一到周五 08:00 起最少 4 个”。 */
export function scheduleText(s: { cron: string; min: number }): string {
  const f = readSchedule(s.cron, s.min)
  return `${f.when === 'cron' ? s.cron : `${WHEN[f.when]} ${f.time}`} 起最少 ${s.min} 个`
}

export const autoscaleForm = (a: Autoscale | null | undefined): AutoscaleForm =>
  a?.max
    ? {
        on: true, min: String(a.min), max: String(a.max), perReplica: a.perReplica ? String(a.perReplica) : '',
        target: String(Math.round((a.target || DEFAULT_TARGET) * 100)), schedules: (a.schedules ?? []).map((s) => readSchedule(s.cron, s.min)),
      }
    : NO_AUTOSCALE

export const autoscaleInput = (f: AutoscaleForm): Autoscale => ({
  min: Number(f.min), max: Number(f.max),
  ...(Number(f.perReplica) ? { perReplica: Number(f.perReplica) } : {}),
  ...(f.target.trim() ? { target: Number(f.target) / 100 } : {}),
  ...(f.schedules.length ? { schedules: f.schedules.map((s) => ({ cron: cronOf(s), min: Number(s.min) })) } : {}),
})

const whole = (text: string) => (/^\d+$/.test(text.trim()) ? Number(text) : NaN)

/** 还不能保存的原因。 */
export function autoscaleProblem(f: AutoscaleForm): string | undefined {
  if (!f.on) return undefined
  const min = whole(f.min)
  const max = whole(f.max)
  if (!(min >= 1)) return '最少要有 1 个副本。'
  if (!max) return '填写最多几个副本。'
  if (max < min) return `最多几个副本不能小于最少的 ${min} 个。`
  if (f.perReplica.trim() && !(whole(f.perReplica) >= 1)) return '每个副本适合同时处理几个请求，应是 1 以上的整数，或者留空。'
  if (f.target.trim() && !(Number(f.target) > 0 && Number(f.target) <= 100)) return '平时用到几成，在 1% 到 100% 之间。'
  for (const [i, s] of f.schedules.entries()) {
    const least = whole(s.min)
    if (s.when === 'cron' ? s.cron.trim().split(/\s+/).length !== 5 : !/^\d{2}:\d{2}$/.test(s.time)) return `时间表第 ${i + 1} 条：${s.when === 'cron' ? '应写成“分 时 日 月 星期”五段' : '填写时间'}。`
    if (!(least >= min && least <= max)) return `时间表第 ${i + 1} 条：最少几个，要在 ${min} 和 ${max} 之间。`
  }
  return undefined
}
