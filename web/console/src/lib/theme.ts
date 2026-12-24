// SPDX-License-Identifier: Apache-2.0
import { useSyncExternalStore } from 'react'

export type Theme = 'auto' | 'light' | 'dark'
const KEY = 'yaihub.theme'
const listeners = new Set<() => void>()

const read = (): Theme => {
  const value = localStorage.getItem(KEY)
  return value === 'light' || value === 'dark' ? value : 'auto'
}

const systemDark = () => window.matchMedia('(prefers-color-scheme: dark)')

/** 总是写出明确的明暗，组件里的 dark: 样式才能只看这一个属性。 */
export function applyTheme(): void {
  const theme = read()
  document.documentElement.dataset.theme = theme === 'auto' ? (systemDark().matches ? 'dark' : 'light') : theme
}

/** 启动时调用一次；选“跟随系统”时，系统切换明暗后跟着变。 */
export function startTheme(): void {
  applyTheme()
  systemDark().addEventListener('change', applyTheme)
}

export function setTheme(theme: Theme): void {
  if (theme === 'auto') localStorage.removeItem(KEY)
  else localStorage.setItem(KEY, theme)
  applyTheme()
  listeners.forEach((fn) => fn())
}

export const useTheme = (): Theme =>
  useSyncExternalStore((fn) => {
    listeners.add(fn)
    return () => listeners.delete(fn)
  }, read)
