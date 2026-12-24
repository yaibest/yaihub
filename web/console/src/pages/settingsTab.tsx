// SPDX-License-Identifier: Apache-2.0
// 全局设置各部分共用的读取、保存和测试按钮。
import { useState, type ReactNode } from 'react'
import { api } from '../api/client.ts'
import { useFreshQuery } from '../api/query.ts'
import type { CheckResult, GlobalSettings, Schemas } from '../api/types.ts'
import { Btn, Load } from '../ui/basic.tsx'
import { act } from '../ui/dialog.tsx'
import { Results } from './Node.tsx'

export interface TabProps {
  current: GlobalSettings
  reload: () => void
}
/** 打开时读一次最新的设置；保存或放弃后重新读取并重建表单。 */
export function GlobalSettingsForm({ view: View }: { view: (props: TabProps) => ReactNode }) {
  const { query, generation, reload } = useFreshQuery('settings', () => api('get', '/settings'))
  return <Load query={query}>{(s) => <View key={generation} current={s} reload={reload} />}</Load>
}

/** 保存时提交完整设置：接口是整体替换，其他部分的内容要原样带上。 */
export const saveSettings = (base: GlobalSettings, patch: Partial<GlobalSettings>, reload: () => void) =>
  act(() => api('put', '/settings', { body: { ...base, ...patch } }), '设置已保存', reload).then((ok) => {
    if (ok) reload()
    return ok
  })

/** 用服务端已保存的设置试一次，所以有未保存的修改时不能点。 */
export function TestButton({ target, name, dirty, label = '测试' }: { target: Schemas['SettingTest']['target']; name?: string; dirty: boolean; label?: string }) {
  const [results, setResults] = useState<CheckResult[]>()
  return (
    <div className="min-w-0 flex-1">
      <Btn need="settings.write" disabled={dirty} title={dirty ? '先保存，再测试' : undefined} onClick={() => {
        setResults(undefined)
        return act(async () => setResults(await api('post', '/settings/test', { body: { target, name: name?.trim() || undefined } })))
      }}>{label}</Btn>
      {dirty && <span className="ml-3 text-[13px] text-muted-foreground">先保存，再测试。</span>}
      {results && <div role="status" className="mt-2"><Results items={results} /></div>}
    </div>
  )
}
