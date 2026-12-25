// SPDX-License-Identifier: Apache-2.0
// 模型广场的地址：把粘贴的内容认成模型，拼出推荐部署的链接。
import type { ModelRef } from '../api/types.ts'
import { href } from './router.ts'

type Ref = Pick<ModelRef, 'source' | 'id' | 'revision'>

/** 认出模型网页的地址、节点上的绝对路径、完整的仓库名；其他内容当作搜索词，返回 undefined。 */
export function parseModel(text: string, fallback: 'modelscope' | 'huggingface'): Ref | undefined {
  const value = text.trim()
  if (value.startsWith('/') && value.length > 1) return { source: 'local', id: value }
  const url = /^(https?:\/\/)?([\w.-]+\.\w+)\/(.+)$/.exec(value)
  const modelscope = /(^|\.)modelscope\.(cn|ai)$/.test(url?.[2] ?? '')
  const known = modelscope || /(^|\.)(huggingface\.co|hf\.co|hf-mirror\.com)$/.test(url?.[2] ?? '')
  if (url && (known || url[1])) {
    if (!known) return undefined
    const parts = url[3]?.split(/[?#]/, 1)[0]?.split('/').filter(Boolean) ?? []
    const [owner, name, view, revision] = modelscope && parts[0] === 'models' ? parts.slice(1) : parts
    if (!owner || !name || ['datasets', 'spaces', 'studios', 'docs'].includes(owner)) return undefined
    const pinned = view === 'tree' || view === 'blob' || view === 'resolve' ? revision : undefined
    return { source: modelscope ? 'modelscope' : 'huggingface', id: `${owner}/${name}`, ...(pinned ? { revision: pinned } : {}) }
  }
  return /^[\w.-]+\/[\w.-]+$/.test(value) ? { source: fallback, id: value } : undefined
}

const withModel = (page: string, ref: Ref, more: Record<string, string | undefined> = {}) => {
  const q = new URLSearchParams({ source: ref.source, model: ref.id })
  for (const [k, v] of Object.entries({ revision: ref.revision, ...more })) if (v) q.set(k, v)
  return `${href(page)}?${q}`
}
/** 推荐部署。 */
export const deployHref = (ref: Ref): string => withModel('deploy', ref)
/** 自定义部署，带着模型进去。 */
export const customHref = (ref: Ref, more?: Record<string, string | undefined>): string => withModel('deploy-new', ref, more)
export const copyHref = (name: string, revision?: number): string =>
  `${href('deploy-new')}?${new URLSearchParams({ from: name, ...(revision ? { revision: String(revision) } : {}) })}`

/** 从地址里取回模型。 */
export function modelFrom(query: URLSearchParams): Ref | undefined {
  const id = query.get('model')
  const source = query.get('source')
  if (!id || !['huggingface', 'modelscope', 'local', 'imported'].includes(source ?? '')) return undefined
  return { source: source as Ref['source'], id, ...(query.get('revision') ? { revision: query.get('revision') ?? undefined } : {}) }
}
