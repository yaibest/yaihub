// SPDX-License-Identifier: Apache-2.0
// 改引擎版本 YAML 里的顶层字段，保留注释和其余内容。
import { parseDocument } from 'yaml'

export function setYamlFields(source: string, fields: Record<string, string>): string {
  const doc = parseDocument(source)
  if (doc.errors.length) return source
  for (const [key, value] of Object.entries(fields)) doc.set(key, value)
  return doc.toString({ lineWidth: 0 })
}

export function readYamlField(source: string, key: string): string {
  const doc = parseDocument(source)
  const value: unknown = doc.errors.length ? undefined : doc.get(key)
  return typeof value === 'string' ? value : ''
}

export const yamlError = (source: string): string | undefined => parseDocument(source).errors[0]?.message
