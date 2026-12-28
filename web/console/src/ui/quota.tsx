// SPDX-License-Identifier: Apache-2.0
// 额度：一天或一个月一共能用多少。项目、个人、密钥三层用同一套显示和表单。
import { cn } from 'cn'
import type { Quota, QuotaUsed } from '../api/types.ts'
import { axis, dateTime } from '../lib/format.ts'
import { Meter } from './basic.tsx'
import { Field, Input, Select } from './form.tsx'
import { Status, WARN } from './status.tsx'

const KINDS = [['tokens', 'token'], ['requests', '个请求'], ['images', '张图片']] as const
const PERIOD = { day: ['每天', '今天'], month: ['每月', '这个月'] } as const
/** 用到几成开始提醒，和控制面发事件的一致。 */
const NEAR = 0.8

/** 一份额度写成一句话，例如“每月 100万 token，3 张图片”。 */
export const quotaText = (q: Quota | null | undefined): string => {
  const parts = KINDS.filter(([key]) => q?.[key]).map(([key, unit]) => `${axis(q?.[key] ?? 0)} ${unit}`)
  return parts.length ? `${PERIOD[q?.period ?? 'month'][0]} ${parts.join('，')}` : '不限'
}

/** 用了多少、还剩多少、什么时候重新开始算。没有设额度时什么都不显示。 */
export function QuotaUse({ quota, used, label, column }: { quota: Quota | null | undefined; used: QuotaUsed | null | undefined; label: string; /** 一行一行排下来时对齐 */ column?: boolean }) {
  if (!quota || !used) return null
  const rows = KINDS.filter(([key]) => quota[key])
  const most = Math.max(...rows.map(([key]) => used[key] / (quota[key] ?? 1)))
  return (
    <div className={cn('grid justify-items-start gap-1', column && 'sm:min-w-66')}>
      {rows.map(([key, unit]) => (
        <span className="row tight" key={key}>
          <Meter value={used[key] / (quota[key] ?? 1)} width={80} label={`${label}已用的${unit}`} />
          <span className="num small">{axis(used[key])} / {axis(quota[key] ?? 0)} {unit}</span>
        </span>
      ))}
      <span className="row small muted gap-y-0!">
        {most >= NEAR && <Status info={{ ...WARN, text: most >= 1 ? '已用完' : '快用完了' }} />}
        <span className="nowrap">{PERIOD[quota.period ?? 'month'][1]}，{dateTime(used.resetsAt).slice(5, 16)} 重新算</span>
      </span>
    </div>
  )
}

export type QuotaForm = Record<'period' | (typeof KINDS)[number][0], string>

export const toQuotaForm = (q: Quota | null | undefined): QuotaForm => ({ period: q?.period ?? 'month', tokens: String(q?.tokens ?? 0), requests: String(q?.requests ?? 0), images: String(q?.images ?? 0) })

/** 三个数都是 0 就是不限，周期也不用交。 */
export function fromQuotaForm(f: QuotaForm): Quota {
  const [tokens, requests, images] = [count(f.tokens), count(f.requests), count(f.images)]
  return tokens + requests + images ? { period: f.period === 'day' ? 'day' : 'month', tokens, requests, images } : {}
}

const count = (text: string) => Math.max(0, Math.floor(Number(text) || 0))

export function QuotaFields({ form, onChange, disabled }: { form: QuotaForm; onChange: (form: QuotaForm) => void; disabled?: boolean }) {
  const input = (key: 'tokens' | 'requests' | 'images', label: string) => {
    const n = count(form[key])
    return (
      <Field label={label} hint={n >= 10_000 ? `也就是 ${axis(n)}` : undefined}>
        <Input type="number" min={0} disabled={disabled} value={form[key]} onChange={(e) => onChange({ ...form, [key]: e.target.value })} />
      </Field>
    )
  }
  return (
    <div className="grid2">
      <Field label="多久算一次"><Select disabled={disabled} value={form.period} onChange={(e) => onChange({ ...form, period: e.target.value })}><option value="day">每天</option><option value="month">每月</option></Select></Field>
      {input('tokens', '一共多少 token')}
      {input('requests', '一共多少个请求')}
      {input('images', '一共多少张图片')}
    </div>
  )
}
