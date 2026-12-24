// SPDX-License-Identifier: Apache-2.0
// 审计日志可能很多，由服务端分页。
import { Download } from 'lucide-react'
import { useState } from 'react'
import { apiPage, download } from '../api/client.ts'
import { useQuery } from '../api/query.ts'
import { dateTime } from '../lib/format.ts'
import { toIso } from '../lib/range.ts'
import { objectHref, setQuery } from '../lib/router.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { Btn, Load, PageHead } from '../ui/basic.tsx'
import { act } from '../ui/dialog.tsx'
import { Input, Toolbar } from '../ui/form.tsx'
import { BAD, OK, Status } from '../ui/status.tsx'
import { ListTable, usePaging } from '../ui/table.tsx'

export function AuditPage() {
  const [filter, setFilter] = useState({ actor: '', object: '', since: '', until: '' })
  const settled = useDebounced(filter)
  const { page, size } = usePaging()
  const range = { actor: settled.actor.trim() || undefined, object: settled.object.trim() || undefined, since: toIso(settled.since), until: toIso(settled.until) }
  const query = useQuery(`audit/${page}/${size}/${JSON.stringify(range)}`, () => apiPage('/audit-logs', { ...range, limit: size, offset: (page - 1) * size }), 15_000)
  const input = (label: string, key: keyof typeof filter, className: string, type = 'text', placeholder = label) => (
    <Input aria-label={label} type={type} placeholder={placeholder} className={className} value={filter[key]} onChange={(e) => {
      setFilter({ ...filter, [key]: e.target.value })
      setQuery({ page: undefined })
    }} />
  )
  return (
    <>
      <PageHead title="审计日志" sub="谁、什么时候、从哪里、改了什么。只能追加，不能修改或删除。">
        <Btn icon={Download} onClick={() => act(() => download('/audit-logs', { ...range, format: 'csv' }, 'yaihub-audit.csv'))}>导出 CSV</Btn>
      </PageHead>
      <Toolbar>
        {input('操作人', 'actor', 'w-40')}
        {input('对象', 'object', 'w-64', 'text', '对象，例如 deployment/qwen4')}
        <span className="flex flex-wrap items-center gap-2 text-muted-foreground">从{input('从', 'since', 'w-52 text-foreground', 'datetime-local')}到{input('到', 'until', 'w-52 text-foreground', 'datetime-local')}</span>
      </Toolbar>
      <Load query={query}>
        {({ items, total }) => (
          <ListTable items={items} total={total} unit="条记录" empty="没有符合条件的记录" head={<tr><th>时间</th><th>操作人</th><th>操作</th><th>对象</th><th>结果</th><th>说明</th><th>来源地址</th></tr>}>
            {(a) => {
              const to = objectHref(a.object)
              const failed = a.status !== undefined && a.status >= 400
              return (
                <tr key={a.id}>
                  <td className="digits">{dateTime(a.time)}</td>
                  <td className="strong nowrap">{a.actor}</td>
                  <td className="mono small nowrap">{a.action}</td>
                  <td className="nowrap">{to ? <a href={to}>{a.object}</a> : a.object}{a.revision ? ` · 修订 ${a.revision}` : ''}</td>
                  <td>{a.status === undefined ? '—' : <Status info={failed ? { ...BAD, text: `失败 ${a.status}` } : { ...OK, text: '成功' }} />}</td>
                  <td className="wrap muted">{a.detail}</td>
                  <td className="mono small muted nowrap">{a.source ?? '—'}</td>
                </tr>
              )
            }}
          </ListTable>
        )}
      </Load>
    </>
  )
}
