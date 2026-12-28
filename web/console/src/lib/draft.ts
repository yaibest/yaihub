// SPDX-License-Identifier: Apache-2.0
// 把推荐的配置带进自定义表单。只放在内存里：刷新后没有了，退回到只带模型。
import type { DeploymentInput } from '../api/types.ts'

export interface Draft {
  input: DeploymentInput
  preset?: string
  service?: string
  /** 从命令导入时，要让用户确认的事。 */
  notes?: readonly string[]
}
let last: { id: string; draft: Draft } | undefined
let count = 0

/** 返回写进地址的编号。 */
export function saveDraft(draft: Draft): string {
  last = { id: String(++count), draft }
  return last.id
}
/** 粘贴的命令。可能带着密钥，所以同样只放在内存里，不写进地址。 */
let pasted: { id: string; command: string } | undefined
export function saveCommand(command: string): string {
  pasted = { id: String(++count), command }
  return pasted.id
}
export const readCommand = (id: string | null): string | undefined => (id && pasted?.id === id ? pasted.command : undefined)
export const readDraft = (id: string | null): Draft | undefined => (id && last?.id === id ? last.draft : undefined)
