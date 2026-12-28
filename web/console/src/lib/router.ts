// SPDX-License-Identifier: Apache-2.0
// hash 路由：#/deployments/<名字>/<标签页>?key=value
import { useMemo, useSyncExternalStore } from 'react'

export interface Route {
  page: string
  args: string[]
  query: URLSearchParams
}

const decode = (text: string): string => {
  try {
    return decodeURIComponent(text)
  } catch {
    return text
  }
}

export function parseHash(hash: string): Route {
  const [path = '', search = ''] = hash.replace(/^#\/?/, '').split('?', 2)
  const [page = '', ...args] = path.split('/').filter(Boolean).map(decode)
  return { page: page || 'overview', args, query: new URLSearchParams(search) }
}

/** 拼出链接；每一段都会编码，名字里可以有斜线。 */
export const href = (...parts: string[]): string => '#/' + parts.map(encodeURIComponent).join('/')

export const go = (target: string): void => {
  location.hash = target
}

const listeners = new Set<() => void>()
const emit = () => listeners.forEach((fn) => fn())

// 有未保存的修改时，地址变了也先停在原来的页面，问过用户再决定
let guard: { hash: string; ask: () => Promise<boolean> } | undefined
let asking = false
let index = 0
const indexOf = (state: unknown) => (state as { index?: number } | null)?.index
const current = () => guard?.hash ?? location.hash

/** 给每条历史记录编号，拦住跳转时才知道该退回几步。 */
const mark = () => {
  index = indexOf(history.state) ?? index + 1
  history.replaceState({ index }, '')
}

async function onHashChange() {
  if (!guard) {
    mark()
    emit()
    return
  }
  const target = location.hash
  if (target === guard.hash) return
  const to = indexOf(history.state)
  const delta = to === undefined ? undefined : to - index
  history.go(delta === undefined ? -1 : -delta)
  if (asking) return
  asking = true
  const leave = await guard.ask()
  asking = false
  if (!leave) return
  guard = undefined
  if (delta === undefined) go(target)
  else history.go(delta)
}

const subscribe = (fn: () => void) => {
  if (listeners.size === 0) {
    index = indexOf(history.state) ?? 0
    history.replaceState({ index }, '')
    window.addEventListener('hashchange', onHashChange)
  }
  listeners.add(fn)
  return () => {
    listeners.delete(fn)
    if (listeners.size === 0) window.removeEventListener('hashchange', onHashChange)
  }
}

/** 有未保存的修改时传入询问方法，传 undefined 取消拦截。关闭或刷新网页时由浏览器询问。 */
export function guardLeave(ask: (() => Promise<boolean>) | undefined): void {
  guard = ask && { hash: guard?.hash ?? location.hash, ask }
}

export function useRoute(): Route {
  const hash = useSyncExternalStore(subscribe, current)
  return useMemo(() => parseHash(hash), [hash])
}

/** 改地址里 ? 后面的筛选条件和页码。push 为真时留下一条历史，可以后退回来。 */
export function setQuery(patch: Record<string, string | undefined>, push = false): void {
  const [path = '', search = ''] = location.hash.split('?', 2)
  const params = new URLSearchParams(search)
  for (const [key, value] of Object.entries(patch)) {
    if (value) params.set(key, value)
    else params.delete(key)
  }
  const next = (path || '#/overview') + (params.size ? `?${params}` : '')
  if (next === location.hash) return
  if (push) location.hash = next
  else {
    history.replaceState({ index }, '', next)
    emit()
  }
}

/** 把事件和待处理事项里的对象（如 deployment/qwen4）变成链接。 */
export function objectHref(object: string): string | undefined {
  const at = object.indexOf('/')
  const kind = at < 0 ? object : object.slice(0, at)
  const name = at < 0 ? '' : object.slice(at + 1)
  switch (kind) {
    case 'deployment':
      return href('deployments', name)
    case 'replica':
      return undefined
    case 'node':
      return href('nodes', name)
    case 'gateway':
      return href('settings', 'platform')
    case 'external':
      return href('settings', 'external')
    case 'model':
      return href('models', name)
    case 'service':
      return `${href('services')}?q=${encodeURIComponent(name)}`
    case 'engine':
      return href('engines')
    case 'project':
      return href('projects', name)
    case 'pool':
      return href('pools', name)
    case 'voice':
      return href('voices')
    case 'benchmark':
      return href('bench', name)
    case 'user':
      return `${href('users')}?q=${encodeURIComponent(name)}`
    case 'directory':
      return href('users', 'identity')
    case 'backup':
      return href('settings', 'backup')
    case 'channel':
    case 'logsink':
      return href('settings', 'delivery')
    case 'apikey':
    case 'api-key':
      return href('keys')
    default:
      return undefined
  }
}
