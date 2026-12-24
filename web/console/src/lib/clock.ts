// SPDX-License-Identifier: Apache-2.0
import { useSyncExternalStore } from 'react'

let now = Date.now()
const listeners = new Set<() => void>()
let timer: ReturnType<typeof setInterval> | undefined

const subscribe = (fn: () => void) => {
  listeners.add(fn)
  timer ??= setInterval(() => {
    now = Date.now()
    listeners.forEach((listener) => listener())
  }, 1000)
  return () => {
    listeners.delete(fn)
    if (listeners.size === 0) {
      clearInterval(timer)
      timer = undefined
    }
  }
}
const read = () => {
  // 没人订阅期间时钟是停的，首次读取时补上
  if (timer === undefined && Math.abs(Date.now() - now) > 1000) now = Date.now()
  return now
}

/** 每秒更新的当前时间（毫秒）。 */
export const useNow = (): number => useSyncExternalStore(subscribe, read)
