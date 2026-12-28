// SPDX-License-Identifier: Apache-2.0
const DASH = '—'

const trim = (value: number, digits: number) => value.toLocaleString('zh-CN', { maximumFractionDigits: digits })

export const num = (value: number | undefined, digits = 0): string => (value === undefined ? DASH : trim(value, digits))

const COMPACT = new Intl.NumberFormat('zh-CN', { notation: 'compact', maximumFractionDigits: 1 })
/** 坐标轴刻度：五位以上写成“万”“亿”，避免超出刻度区。 */
export const axis = (value: number): string => (Math.abs(value) >= 10_000 ? COMPACT.format(value) : trim(value, 2))

/** 金额，不带货币：一元以上写到分，更小的写三位有效数字，免得都成了 0。 */
export const money = (value: number): string =>
  Math.abs(value) >= 1 ? axis(value) : value.toLocaleString('zh-CN', { maximumSignificantDigits: 3 })

function scale(value: number, base: number, units: readonly string[]): string {
  let at = 0
  while (value >= base && at < units.length - 1) {
    value /= base
    at++
  }
  return `${trim(value, value >= 100 || at === 0 ? 0 : 1)} ${units[at]}`
}
/** 文件和磁盘：十进制，与磁盘厂商和模型仓库的写法一致。 */
export const bytes = (value: number | undefined): string =>
  value === undefined ? DASH : scale(value, 1000, ['B', 'KB', 'MB', 'GB', 'TB', 'PB'])
/** 显存和内存：二进制。 */
export const gib = (value: number | undefined): string => (value === undefined ? DASH : `${trim(value / 2 ** 30, 1)} GiB`)

export const percent = (ratio: number | undefined, digits = 0): string =>
  ratio === undefined ? DASH : `${trim(ratio * 100, digits)}%`

/** 时长，单位秒。 */
export function duration(seconds: number): string {
  const s = Math.max(0, Math.round(seconds))
  if (s < 60) return `${s} 秒`
  if (s < 3600) return s % 60 ? `${Math.floor(s / 60)} 分 ${s % 60} 秒` : `${s / 60} 分钟`
  if (s < 86400) {
    const m = Math.floor((s % 3600) / 60)
    return `${Math.floor(s / 3600)} 小时${m ? ` ${m} 分` : ''}`
  }
  const h = Math.floor((s % 86400) / 3600)
  return `${Math.floor(s / 86400)} 天${h ? ` ${h} 小时` : ''}`
}

export function ago(at: string | null | undefined, now: number): string {
  if (!at) return DASH
  const seconds = Math.round((now - Date.parse(at)) / 1000)
  if (seconds < 5) return '刚刚'
  if (seconds < 60) return `${seconds} 秒前`
  if (seconds < 3600) return `${Math.floor(seconds / 60)} 分钟前`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} 小时前`
  if (seconds < 30 * 86400) return `${Math.floor(seconds / 86400)} 天前`
  return dateTime(at)
}

const DATE_TIME = new Intl.DateTimeFormat('zh-CN', {
  year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
})
export const dateTime = (at: string | null | undefined): string => (at ? DATE_TIME.format(new Date(at)) : DASH)

const CLOCK = new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
export const clock = (unixSeconds: number): string => CLOCK.format(new Date(unixSeconds * 1000))

const DAY = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit' })
/** 图表的时间刻度：跨度超过一天时写日期；相同的文字只留第一个。 */
export function timeMarks(start: number, end: number, count: number): { at: number; text: string }[] {
  const label = (t: number) => (end - start > 86_400 ? DAY.format(new Date(t * 1000)) : clock(t))
  const all = Array.from({ length: count }, (_, i) => start + ((end - start) * i) / (count - 1)).map((at) => ({ at, text: label(at) }))
  return all.filter((m, i) => m.text !== all[i - 1]?.text)
}

export const shortHash = (text: string): string => (/^[0-9a-f]{12,}$/i.test(text) ? text.slice(0, 10) : text)

const KINDS: Record<string, string> = {
  chat: '对话', embedding: '向量', rerank: '重排', asr: '语音识别', tts: '语音合成', image: '图片生成',
}
export const kindLabel = (kind: string | undefined): string => (kind ? (KINDS[kind] ?? kind) : '未识别')

const SOURCES: Record<string, string> = {
  huggingface: 'Hugging Face', modelscope: 'ModelScope', local: '本地路径', imported: '本地导入',
}
export const sourceLabel = (source: string): string => SOURCES[source] ?? source

/** 卡被占用：自己能看到的部署，或者看不到的其他项目。 */
export const busy = (d: { deployment?: string; hidden?: boolean }): boolean => Boolean(d.deployment || d.hidden)
