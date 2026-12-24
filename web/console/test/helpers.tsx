// SPDX-License-Identifier: Apache-2.0
import { render, screen, within, type Screen } from '@testing-library/react'
import type { UserEvent } from '@testing-library/user-event'
import { vi } from 'vitest'
import { createMock, type Mock } from '../mock/server.ts'
import { App } from '../src/App.tsx'
import { setToken } from '../src/api/session.ts'

export interface Call {
  method: string
  path: string
  body: unknown
}

/** 用假控制面代替网络，并记下全部请求。 */
export function useMockServer(): { mock: Mock; calls: Call[] } {
  const mock = createMock()
  const calls: Call[] = []
  vi.stubGlobal('fetch', async (input: string, init: RequestInit = {}) => {
    calls.push({ method: init.method ?? 'GET', path: input.replace('/api/v1', ''), body: typeof init.body === 'string' ? JSON.parse(init.body) : init.body })
    const form = init.body instanceof FormData ? init.body : undefined
    const headers = new Headers(init.headers)
    if (form) headers.set('Content-Type', 'multipart/form-data')
    const request = new Request(`http://mock${input}`, { method: init.method, headers, body: form ? 'form' : init.body })
    // jsdom 的 FormData 传不进 Node 的 Request，直接交给假控制面
    if (form) request.formData = async () => form as Awaited<ReturnType<Request['formData']>>
    return mock.handle(request)
  })
  return { mock, calls }
}

export function openApp(user: string, hash: string) {
  setToken(`mock-${user}`)
  location.hash = hash
  return render(<App />)
}

type Scope = ReturnType<typeof within> | Screen

/** 按标题找一块面板。 */
export const panel = async (title: string | RegExp) =>
  within((await screen.findByRole('heading', { level: 2, name: title })).closest('section') as HTMLElement)

/** 名称和值成对的列表里，某个名称的值。 */
export const fact = (scope: Scope, name: string) => scope.getByText(name, { selector: 'dt' }).nextElementSibling?.textContent

/** 第一列是 name 的那一行，各格的文字。 */
export const row = (scope: Scope, name: string | RegExp) =>
  within(scope.getByText(name, { selector: 'td' }).closest('tr') as HTMLElement).getAllByRole('cell').map((c) => c.textContent)

/** 确认框里的内容。 */
export const confirmBox = async (name: string) => within(await screen.findByRole('alertdialog', { name }))

/** 在下拉框里选一项。 */
export async function choose(user: UserEvent, control: HTMLElement, option: string | RegExp) {
  await user.click(control)
  await user.click(await screen.findByRole('option', { name: option }))
}

/** 点表格某一行“⋯”菜单里的一项。 */
export async function rowAction(user: UserEvent, name: string, action: string) {
  await user.click(await screen.findByRole('button', { name: `${name} 的操作` }))
  await user.click(await screen.findByRole('menuitem', { name: action }))
}
