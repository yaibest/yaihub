// SPDX-License-Identifier: Apache-2.0
// 管理接口客户端：路径、参数、请求体、响应的类型全部来自 OpenAPI。
import type { paths } from './schema.gen.ts'
import { getToken, setToken } from './session.ts'

export const API_PREFIX = '/api/v1'
const TIMEOUT_MS = 30_000

type Method = 'get' | 'post' | 'put' | 'delete'
type PathsWith<M extends Method> = {
  [P in keyof paths]: paths[P][M] extends { responses: unknown } ? P : never
}[keyof paths]

type JsonOf<T> = T extends { content: { 'application/json': infer J } } ? J : undefined
type ResultOf<O> = O extends { responses: infer R }
  ? R extends { 200: infer T }
    ? JsonOf<T>
    : R extends { 201: infer T }
      ? JsonOf<T>
      : undefined
  : never
type PathOf<O> = O extends { parameters: { path: infer P } } ? { path: P } : { path?: undefined }
type QueryOf<O> = O extends { parameters: { query?: infer Q } } ? { query?: Q } : { query?: undefined }
type BodyOf<O> = O extends { requestBody: { content: { 'application/json': infer B } } }
  ? { body: B }
  : O extends { requestBody?: { content: { 'application/json': infer B } } }
    ? { body?: B }
    : { body?: undefined }
type Options<O> = PathOf<O> & QueryOf<O> & BodyOf<O> & { signal?: AbortSignal }
type Args<O> = Record<never, never> extends Options<O> ? [options?: Options<O>] : [options: Options<O>]

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message)
    this.name = 'ApiError'
  }
  /** 控制面正在切换主实例，或者连不上：过几秒自动再试。 */
  get isTransient(): boolean {
    return this.status === 503 || this.status === 0
  }
  /** 内容在编辑期间被其他人改过。 */
  get isStale(): boolean {
    return this.code === 'stale'
  }
}

export function buildUrl(path: string, params?: object, query?: object): string {
  const filled = path.replace(/\{(\w+)\}/g, (_, key: string) =>
    encodeURIComponent(String((params as Record<string, unknown> | undefined)?.[key] ?? '')),
  )
  const search = new URLSearchParams()
  for (const [key, value] of Object.entries(query ?? {})) {
    if (value !== undefined && value !== '') search.set(key, String(value))
  }
  const text = search.toString()
  return API_PREFIX + filled + (text ? `?${text}` : '')
}

async function toError(res: Response): Promise<ApiError> {
  let code = 'internal'
  let message = `请求失败（HTTP ${res.status}）。请稍后重试；仍失败时查看控制面日志。`
  try {
    const body = (await res.json()) as {
      code?: string
      message?: string
      error?: { message?: string; code?: string }
    }
    code = body.code ?? body.error?.code ?? code
    message = body.message ?? body.error?.message ?? message
  } catch {
    // 响应体不是 JSON（例如网关超时页面），用默认信息
  }
  return new ApiError(res.status, code, message)
}

/** 带令牌的底层请求；401 时清除令牌，界面随之回到登录页。 */
export async function send(url: string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers)
  const token = getToken()
  if (token) headers.set('Authorization', `Bearer ${token}`)
  let res: Response
  try {
    res = await fetch(url, { ...init, headers })
  } catch (cause) {
    if (init.signal?.aborted && !(init.signal.reason instanceof DOMException && init.signal.reason.name === 'TimeoutError'))
      throw cause
    throw new ApiError(0, 'network', '连不上控制面。请检查网络，或确认控制面正在运行。正在运行的副本不受影响。')
  }
  if (!res.ok) {
    const error = await toError(res)
    // 只有当前令牌失效才退出登录，避免旧请求的 401 清掉新令牌
    if (res.status === 401 && token && token === getToken()) setToken(null)
    throw error
  }
  return res
}

const mutationListeners = new Set<() => void>()
/** 每次修改成功后通知，正在显示的数据据此刷新。 */
export function onMutation(fn: () => void): () => void {
  mutationListeners.add(fn)
  return () => mutationListeners.delete(fn)
}
/** 只试算、不落库的请求。 */
const isDryRun = (body: unknown): boolean => typeof body === 'object' && body !== null && 'dryRun' in body && body.dryRun === true
const READ_ONLY_POSTS = new Set<string>(['/login', '/deployments/preview', '/deployments/recommend', '/models/identify', '/node-tokens', '/auth/oidc/exchange', '/settings/test'])

export async function api<M extends Method, P extends PathsWith<M>>(
  method: M,
  path: P,
  ...args: Args<paths[P][M]>
): Promise<ResultOf<paths[P][M]>> {
  const options = ((args as [unknown?])[0] ?? {}) as { path?: object; query?: object; body?: unknown; signal?: AbortSignal }
  const timeout = AbortSignal.timeout(TIMEOUT_MS)
  const res = await send(buildUrl(path as string, options.path, options.query), {
    method: method.toUpperCase(),
    signal: options.signal ? AbortSignal.any([options.signal, timeout]) : timeout,
    ...(options.body === undefined
      ? {}
      : { body: JSON.stringify(options.body), headers: { 'Content-Type': 'application/json' } }),
  })
  const data = res.status === 204 ? undefined : await res.json()
  if (method !== 'get' && !READ_ONLY_POSTS.has(path as string) && !isDryRun(options?.body)) mutationListeners.forEach((fn) => fn())
  return data as ResultOf<paths[P][M]>
}

/** 读取由服务端分页的列表：总条数在响应头里。 */
export async function apiPage<P extends PathsWith<'get'>>(
  path: P,
  query: QueryOf<paths[P]['get']>['query'] & object,
): Promise<{ items: ResultOf<paths[P]['get']>; total: number }> {
  const res = await send(buildUrl(path as string, undefined, query), { signal: AbortSignal.timeout(TIMEOUT_MS) })
  const items = (await res.json()) as ResultOf<paths[P]['get']>
  return { items, total: Number(res.headers.get('X-Total-Count') ?? (Array.isArray(items) ? items.length : 0)) }
}

/** 上传表单（音色的参考音频）或一个文件；大小由服务端限制，所以给足时间。 */
export async function upload<T>(path: string, body: FormData | ArrayBuffer): Promise<T> {
  const res = await send(buildUrl(path), { method: 'POST', body, signal: AbortSignal.timeout(5 * 60_000) })
  const data = (await res.json()) as T
  mutationListeners.forEach((fn) => fn())
  return data
}

/** 下载 CSV 等文件（浏览器直接打开链接带不了令牌）。 */
export async function download(path: string, query: object, filename: string): Promise<void> {
  const res = await send(buildUrl(path, undefined, query))
  saveBlob(await res.blob(), filename)
}

export function saveBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = filename
  link.click()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}
