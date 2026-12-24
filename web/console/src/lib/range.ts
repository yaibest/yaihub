// SPDX-License-Identifier: Apache-2.0
/** datetime-local 输入框的值（本地时间）转成接口要的 ISO 时间。 */
export const toIso = (local: string): string | undefined => {
  if (!local) return undefined
  const at = new Date(local)
  return Number.isNaN(at.getTime()) ? undefined : at.toISOString()
}

export const toLocalInput = (ms: number): string => {
  const at = new Date(ms)
  return new Date(ms - at.getTimezoneOffset() * 60_000).toISOString().slice(0, 16)
}
