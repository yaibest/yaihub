// SPDX-License-Identifier: Apache-2.0
// 给生成的文件补上许可证标识。
import { readFileSync, writeFileSync } from 'node:fs'

const line = '// SPDX-License-Identifier: Apache-2.0\n'
for (const file of process.argv.slice(2)) {
  const text = readFileSync(file, 'utf8')
  if (!text.startsWith(line)) writeFileSync(file, line + text)
}
