// SPDX-License-Identifier: Apache-2.0
// 对源文件的约束：颜色只用设计变量，每个文件带许可证标识。
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { expect, it } from 'vitest'

const files = ['src', 'mock', 'test', 'scripts'].flatMap((dir) =>
  readdirSync(dir, { recursive: true, withFileTypes: true }).filter((f) => f.isFile() && f.name !== 'LICENSE').map((f) => join(f.parentPath, f.name)))

it('每个源文件首行有许可证标识', () => {
  expect(files.filter((f) => !readFileSync(f, 'utf8').split('\n', 1)[0]?.includes('SPDX-License-Identifier: Apache-2.0'))).toEqual([])
})
it('组件和样式里没有写死的颜色', () => {
  const color = /#[0-9a-f]{3,8}\b(?!\/)|\b(?:rgba?|hsla?|oklch)\(/i
  const bad = files.filter((f) => f.startsWith('src') && !f.endsWith('schema.gen.ts')).flatMap((f) =>
    readFileSync(f, 'utf8').split('\n').filter((line) => color.test(line)).map((line) => `${f}: ${line.trim()}`))
  expect(bad).toEqual([])
})
it('样式里用到的变量都有定义', () => {
  const css = readFileSync('src/styles.css', 'utf8')
  const defined = new Set([...(readFileSync('../../docs/design/tokens/tokens.css', 'utf8') + css).matchAll(/(--[\w-]+)\s*:/g)].map((m) => m[1]))
  expect([...css.matchAll(/var\((--[\w-]+)/g)].map((m) => m[1]).filter((name) => !defined.has(name))).toEqual([])
})
