// SPDX-License-Identifier: Apache-2.0
// 列表页的表格：表头和分页固定，只有行在滚动；页码和每页条数写在地址里。
import { cn } from 'cn'
import { ChevronLeftIcon, ChevronRightIcon } from 'lucide-react'
import { useEffect, useRef, type ReactNode } from 'react'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { setQuery, useRoute } from '../lib/router.ts'
import { Empty } from './basic.tsx'
import { Input, Select } from './form.tsx'

export const PAGE_SIZES = [10, 20, 50, 100]
const DEFAULT_SIZE = 20

/** 地址里的页码和每页条数。写错时按默认处理。 */
export function usePaging(): { page: number; size: number } {
  const { query } = useRoute()
  const size = Number(query.get('size'))
  return { page: Math.max(1, Math.trunc(Number(query.get('page'))) || 1), size: PAGE_SIZES.includes(size) ? size : DEFAULT_SIZE }
}

export function ListTable<T>({ items, unit, head, empty, total: serverTotal, children }: {
  items: readonly T[]
  /** 写在总数后面，例如“个用户”。 */
  unit: string
  /** 表头的一行 <tr>。 */
  head: ReactNode
  empty: ReactNode
  /** 服务端分页时传总条数，这时 items 就是当前页。 */
  total?: number
  /** 把一项渲染成一行 <tr>。 */
  children: (item: T) => ReactNode
}) {
  const asked = usePaging()
  const box = useRef<HTMLDivElement>(null)
  const { size } = asked
  const total = serverTotal ?? items.length
  const pages = Math.max(1, Math.ceil(total / size))
  const page = Math.min(pages, asked.page)
  const start = (page - 1) * size
  const shown = serverTotal === undefined ? items.slice(start, start + size) : items

  useEffect(() => {
    if (box.current) box.current.scrollTop = 0
  }, [page, size])
  const go = (nextPage: number, nextSize = size) => {
    setQuery({ page: nextPage > 1 ? String(nextPage) : undefined, size: nextSize === DEFAULT_SIZE ? undefined : String(nextSize) }, true)
    // 整页滚动时（手机、矮窗口），翻页后回到表格开头
    if (box.current && box.current.scrollHeight <= box.current.clientHeight) box.current.scrollIntoView({ block: 'start' })
  }
  if (total === 0) return <Card className="shrink-0 py-6"><Empty>{empty}</Empty></Card>
  return (
    <Card data-fill className={cn('shrink-0 gap-0 py-0 roomy:min-h-0 roomy:shrink', pages > 1 && 'roomy:flex-1', shown.length > 4 && 'roomy:min-h-72')}>
      <div ref={box} className="data-table list-table roomy:min-h-0 roomy:flex-1 roomy:overflow-y-auto">
        <table><thead>{head}</thead><tbody>{shown.map(children)}</tbody></table>
      </div>
      <Pager total={total} unit={unit} page={page} pages={pages} size={size} start={start} onGo={go} />
    </Card>
  )
}

/** 固定 7 个位置，翻页时按钮不会左右跳。 */
export function pageSlots(page: number, pages: number): (number | '…')[] {
  const range = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => from + i)
  if (pages <= 7) return range(1, pages)
  if (page <= 4) return [...range(1, 5), '…', pages]
  if (page >= pages - 3) return [1, '…', ...range(pages - 4, pages)]
  return [1, '…', page - 1, page, page + 1, '…', pages]
}

function Pager({ total, unit, page, pages, size, start, onGo }: {
  total: number
  unit: string
  page: number
  pages: number
  size: number
  start: number
  onGo: (page: number, size?: number) => void
}) {
  return (
    <div className="flex min-h-13 shrink-0 flex-wrap items-center gap-x-6 gap-y-3 border-t px-5 py-2.5 text-muted-foreground tabular-nums">
      <span>共 {total.toLocaleString('zh-CN')} {unit}{pages > 1 && `，当前第 ${start + 1}–${Math.min(total, start + size)}`}</span>
      {total > Math.min(...PAGE_SIZES) && (
        <div className="flex flex-wrap items-center gap-x-6 gap-y-3 sm:ml-auto">
          <Select size="sm" aria-label="每页条数" className="w-fit" value={size} onChange={(e) => onGo(Math.floor(start / Number(e.target.value)) + 1, Number(e.target.value))}>
            {PAGE_SIZES.map((n) => <option key={n} value={n}>{`每页 ${n} 条`}</option>)}
          </Select>
          {pages > 1 && (
            <nav aria-label="分页" className="flex items-center gap-1">
              <Button variant="ghost" size="icon-sm" aria-label="上一页" disabled={page === 1} onClick={() => onGo(page - 1)}><ChevronLeftIcon /></Button>
              {pageSlots(page, pages).map((n, i) => n === '…' ? <span key={`gap-${i}`} aria-hidden className="w-8 text-center">…</span> : (
                <Button key={n} variant={n === page ? 'default' : 'ghost'} size="sm" className="min-w-8 px-2 tabular-nums" aria-label={`第 ${n} 页`} aria-current={n === page ? 'page' : undefined} onClick={() => onGo(n)}>{n}</Button>
              ))}
              <Button variant="ghost" size="icon-sm" aria-label="下一页" disabled={page === pages} onClick={() => onGo(page + 1)}><ChevronRightIcon /></Button>
            </nav>
          )}
          {pages > 7 && (
            <form className="hidden items-center gap-2 lg:flex" onSubmit={(e) => {
              e.preventDefault()
              const n = Math.trunc(Number(new FormData(e.currentTarget).get('page')))
              if (n >= 1) onGo(Math.min(n, pages))
              e.currentTarget.reset()
            }}>
              跳到<Input name="page" inputMode="numeric" aria-label="跳到第几页" className="h-8 w-14 text-center" />页
            </form>
          )}
        </div>
      )}
    </div>
  )
}
