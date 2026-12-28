// SPDX-License-Identifier: Apache-2.0
// 有效期：还剩几天，能选多长。服务账号的令牌和个人密钥共用。
const DAY = 86_400_000

/** 过期的、快过期的写清楚：一过期，用它的程序就停了。剩下不到 soon 天算快过期。 */
export function expiry(at: string, now: number, soon = 14): { text: string; state: 'expired' | 'soon' | 'ok' } {
  const left = Date.parse(at) - now
  if (left <= 0) return { text: '已过期', state: 'expired' }
  const days = Math.floor(left / DAY)
  return { text: days ? `还有 ${days} 天到期` : '不到 1 天就到期', state: days < soon ? 'soon' : 'ok' }
}

/** 有效期的选项：[天数, 文字]。 */
export const VALIDITY: readonly (readonly [number, string])[] = [[30, '30 天'], [90, '90 天'], [180, '180 天'], [365, '1 年']]
