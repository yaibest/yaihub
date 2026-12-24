// SPDX-License-Identifier: Apache-2.0
// 表单里“每行一个”的文本和结构之间的转换。
export const toLines = (text: string): string[] => text.split('\n').map((line) => line.trim()).filter(Boolean)
export const fromLines = (lines: readonly string[] | undefined): string => (lines ?? []).join('\n')

/** 每行一个“键=值”；没有等号的行忽略，值里可以有等号。 */
export function toPairs(text: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const line of toLines(text)) {
    const at = line.indexOf('=')
    if (at > 0) out[line.slice(0, at).trim()] = line.slice(at + 1).trim()
  }
  return out
}
export const fromPairs = (pairs: Record<string, string> | undefined): string =>
  Object.entries(pairs ?? {}).map(([key, value]) => `${key}=${value}`).join('\n')

/** 检查“键=值”文本，返回第一行写错的内容。 */
export const badPair = (text: string): string | undefined => toLines(text).find((line) => line.indexOf('=') <= 0)

/** 去掉空字符串、空数组、空对象，避免把“没填”提交成“改成空”。 */
export function compact<T extends object>(value: T): T {
  const out: Record<string, unknown> = {}
  for (const [key, item] of Object.entries(value)) {
    if (item === undefined || item === null || item === '') continue
    if (Array.isArray(item)) {
      if (item.length) out[key] = item
    } else if (typeof item === 'object') {
      const inner = compact(item as object)
      if (Object.keys(inner).length) out[key] = inner
    } else out[key] = item
  }
  return out as T
}
