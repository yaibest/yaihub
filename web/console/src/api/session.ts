// SPDX-License-Identifier: Apache-2.0
// 登录令牌保存在 localStorage；令牌变化时通知界面。
import { useSyncExternalStore } from 'react'

const KEY = 'yaihub.token'
const listeners = new Set<() => void>()

export const getToken = (): string | null => localStorage.getItem(KEY)

export function setToken(token: string | null): void {
  if (token === null) localStorage.removeItem(KEY)
  else localStorage.setItem(KEY, token)
  listeners.forEach((fn) => fn())
}

function subscribe(fn: () => void): () => void {
  listeners.add(fn)
  window.addEventListener('storage', fn)
  return () => {
    listeners.delete(fn)
    window.removeEventListener('storage', fn)
  }
}

export const useToken = (): string | null => useSyncExternalStore(subscribe, getToken)
