// SPDX-License-Identifier: Apache-2.0
// 服务的单价：前三项按每百万 token，图片按张。
import type { ServicePrice } from '../api/types.ts'
import { num } from './format.ts'

/** 写成一行，例如“输入 2、输出 8 元/百万 token”。没填的项不写，都没填就是空的。 */
export function priceText(p: ServicePrice | null | undefined, currency: string): string {
  const tokens = ([['输入', p?.input], ['缓存命中', p?.cachedInput], ['输出', p?.output]] as const).filter(([label, v]) => v || (label === '缓存命中' && v === 0))
  return [
    tokens.length > 0 && `${tokens.map(([label, v]) => `${label} ${num(v ?? 0, 6)}`).join('、')} ${currency}/百万 token`,
    p?.image && `${num(p.image, 6)} ${currency}/张`,
  ].filter(Boolean).join('；')
}

export type PriceForm = Record<'input' | 'cachedInput' | 'output' | 'image', string>

const text = (v: number | null | undefined) => (v === undefined || v === null ? '' : String(v))
export const toPriceForm = (p: ServicePrice | null | undefined): PriceForm => ({ input: text(p?.input || undefined), cachedInput: text(p?.cachedInput), output: text(p?.output || undefined), image: text(p?.image || undefined) })

/** 都空着就是不算成本。缓存命中空着时和输入一样，填 0 才是不要钱。 */
export function fromPriceForm(f: PriceForm): ServicePrice | undefined {
  const price = (v: string) => Math.max(0, Number(v) || 0) || undefined
  const out = { input: price(f.input), output: price(f.output), image: price(f.image) }
  const cached = f.cachedInput.trim() === '' ? undefined : (price(f.cachedInput) ?? 0)
  return out.input || out.output || out.image || cached ? { ...out, cachedInput: cached } : undefined
}
