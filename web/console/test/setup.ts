// SPDX-License-Identifier: Apache-2.0
import { cleanup } from '@testing-library/react'
import { afterEach, vi } from 'vitest'
import { clearQueries } from '../src/api/query.ts'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
  clearQueries()
  location.hash = ''
})

// jsdom 没有这几样，组件库会用到
window.matchMedia = ((query: string) => ({ matches: false, media: query, addEventListener: () => undefined, removeEventListener: () => undefined })) as unknown as typeof window.matchMedia
globalThis.ResizeObserver ??= class { observe() { /* 不需要 */ } unobserve() { /* 不需要 */ } disconnect() { /* 不需要 */ } }
Element.prototype.scrollIntoView = () => undefined
Element.prototype.getAnimations ??= () => []

// jsdom 没有实现滚动；和新版浏览器一样返回 Promise
window.scrollTo = (() => Promise.resolve()) as unknown as typeof window.scrollTo
