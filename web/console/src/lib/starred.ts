// SPDX-License-Identifier: Apache-2.0
// 收藏的组织。是个人习惯，只记在这个浏览器里。
import { useSyncExternalStore } from 'react'

const KEY = 'yaihub.starred'
const MAX = 12
const listeners = new Set<() => void>()
const read = () => localStorage.getItem(KEY) ?? ''
const subscribe = (fn: () => void) => {
  listeners.add(fn)
  window.addEventListener('storage', fn)
  return () => {
    listeners.delete(fn)
    window.removeEventListener('storage', fn)
  }
}

/** 每一项是“来源/组织”，新收藏的在前。 */
export function useStarred() {
  const all = useSyncExternalStore(subscribe, read).split('\n').filter(Boolean)
  const has = (source: string, owner: string) => all.includes(`${source}/${owner}`)
  return {
    has,
    list: (source: string) => all.filter((x) => x.startsWith(`${source}/`)).map((x) => x.slice(source.length + 1)),
    toggle: (source: string, owner: string) => {
      const item = `${source}/${owner}`
      const next = has(source, owner) ? all.filter((x) => x !== item) : [item, ...all].slice(0, MAX)
      localStorage.setItem(KEY, next.join('\n'))
      listeners.forEach((fn) => fn())
    },
  }
}
