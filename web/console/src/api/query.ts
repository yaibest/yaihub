// SPDX-License-Identifier: Apache-2.0
// 读取数据：按 key 缓存，定时刷新；修改成功或收到事件时立即刷新正在显示的数据。
import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { ApiError, onMutation } from './client.ts'

interface Entry {
  data?: unknown
  error?: Error
}
export interface Query<T> {
  data?: T
  error?: Error
}

const EMPTY: Entry = {}
const entries = new Map<string, Entry>()
const listeners = new Set<() => void>()
const active = new Set<() => void>()
const latest = new Map<string, number>()
let sequence = 0

const emit = () => listeners.forEach((fn) => fn())
const subscribe = (fn: () => void) => {
  listeners.add(fn)
  return () => listeners.delete(fn)
}

export function refreshAll(): void {
  active.forEach((fn) => fn())
}
onMutation(refreshAll)

export function clearQueries(): void {
  entries.clear()
  latest.clear()
  emit()
}

const RETRY_MS = 3000

/** 返回这次读取的错误，供调用方决定要不要很快再试。 */
async function fetchInto(key: string, load: () => Promise<unknown>): Promise<Error | undefined> {
  const ticket = ++sequence
  latest.set(key, ticket)
  let entry: Entry
  try {
    entry = { data: await load() }
  } catch (error) {
    // 刷新失败时保留旧数据，同时给出错误
    entry = { data: entries.get(key)?.data, error: error instanceof Error ? error : new Error(String(error)) }
  }
  // 较早发出、较晚返回的响应不能覆盖新数据
  if (latest.get(key) !== ticket) return undefined
  entries.set(key, entry)
  emit()
  return entry.error
}

/** key 为 null 时不读取。every 为 0 时不定时刷新。 */
export function useQuery<T>(key: string | null, load: () => Promise<T>, every = 5000): Query<T> {
  const loader = useRef(load)
  useEffect(() => {
    loader.current = load
  })
  const entry = useSyncExternalStore(
    subscribe,
    useCallback(() => (key === null ? EMPTY : (entries.get(key) ?? EMPTY)), [key]),
  )
  useEffect(() => {
    if (key === null) return
    let retry: ReturnType<typeof setTimeout> | undefined
    let live = true
    const refresh = () => {
      clearTimeout(retry)
      void fetchInto(key, () => loader.current()).then((error) => {
        // 控制面切换主实例通常只要几秒，不等下一次定时刷新
        if (live && error instanceof ApiError && error.isTransient) retry = setTimeout(refresh, RETRY_MS)
      })
    }
    refresh()
    active.add(refresh)
    const timer = every
      ? setInterval(() => {
          if (!document.hidden) refresh()
        }, every)
      : undefined
    return () => {
      live = false
      clearTimeout(retry)
      active.delete(refresh)
      clearInterval(timer)
    }
  }, [key, every])
  return entry as Query<T>
}

let generations = 0
/**
 * 编辑表单用：每次打开都重新读取，不用缓存里的旧版本。
 * generation 变化时表单应当重建；reload 丢弃当前编辑并重新读取。
 */
export function useFreshQuery<T>(key: string, load: () => Promise<T>): { query: Query<T>; generation: number; reload: () => void } {
  const [generation, setGeneration] = useState(() => ++generations)
  const query = useQuery(`edit/${key}/${generation}`, load, 0)
  return { query, generation, reload: () => setGeneration(++generations) }
}
