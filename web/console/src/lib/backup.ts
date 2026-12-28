// SPDX-License-Identifier: Apache-2.0
// 备份存到哪里：表单里分开填，接口里是一个地址。
export interface BackupPlace {
  kind: 'dir' | 's3'
  dir: string
  endpoint: string
  bucket: string
  prefix: string
  region: string
}

const EMPTY: BackupPlace = { kind: 'dir', dir: '', endpoint: '', bucket: '', prefix: '', region: '' }

export function parsePlace(location: string | undefined): BackupPlace {
  const text = location ?? ''
  const m = /^s3:\/\/([^/?]*)([^?]*)(?:\?(.*))?$/.exec(text)
  if (!m) return { ...EMPTY, dir: text }
  const query = new URLSearchParams(m[3] ?? '')
  return { ...EMPTY, kind: 's3', bucket: m[1] ?? '', prefix: decodeURI(m[2] ?? '').replace(/^\/+|\/+$/g, ''), endpoint: query.get('endpoint') ?? '', region: query.get('region') ?? '' }
}

export function formatPlace(p: BackupPlace): string {
  if (p.kind === 'dir') return p.dir.trim()
  const prefix = p.prefix.trim().replace(/^\/+|\/+$/g, '')
  const query = [['endpoint', p.endpoint.trim()], ['region', p.region.trim()]].filter(([, value]) => value).map(([key, value]) => `${key}=${encodeURIComponent(value ?? '')}`).join('&')
  return `s3://${p.bucket.trim()}${prefix && `/${encodeURI(prefix).replace(/[?#]/g, encodeURIComponent)}`}${query && `?${query}`}`
}

/** 填得不对的地方；没有问题时是 undefined。 */
export function placeProblem(p: BackupPlace): string | undefined {
  if (p.kind === 'dir') return p.dir.trim() && !p.dir.trim().startsWith('/') ? '目录要以 / 开头。' : undefined
  if (p.endpoint.trim() && !/^https?:\/\/[^\s/]+\/?$/.test(p.endpoint.trim())) return '对象存储的地址要写成 https://主机:端口。'
  return /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(p.bucket.trim()) ? undefined : '要填存储桶的名字：3–63 位小写字母、数字、点和短横线。'
}
