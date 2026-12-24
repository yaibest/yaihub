import * as React from "react"
import { ChevronLeftIcon, ChevronRightIcon } from "lucide-react"
import { SimpleSelect } from "@/components/common"
import { Button } from "@/components/ui/button"
import { Card } from "@/components/ui/card"
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty"
import { Input } from "@/components/ui/input"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { useQuery } from "@/lib/router"
import { cn } from "@/lib/utils"

export type Column<T> = { key: string; title: React.ReactNode; cell: (row: T) => React.ReactNode; className?: string }

const SIZES = [10, 20, 50, 100]
const DEFAULT_SIZE = 20

/**
 * 列表页统一用它。表头和分页固定，只有行在滚动；横向放不下时，第一列和操作列固定。
 * 页码和每页条数写在地址里。
 */
export function DataTable<T>({ rows, columns, rowKey, unit, empty }: {
  rows: T[]
  columns: Column<T>[]
  rowKey: (row: T) => string
  /** 写在总数后面，例如“个用户” */
  unit: string
  empty: { title: string; description?: string }
}) {
  const { params, update } = useQuery()
  const box = React.useRef<HTMLDivElement>(null)
  const asked = Number(params.get("size"))
  const size = SIZES.includes(asked) ? asked : DEFAULT_SIZE
  const pages = Math.max(1, Math.ceil(rows.length / size))
  const page = Math.min(pages, Math.max(1, Math.trunc(Number(params.get("page"))) || 1))
  const start = (page - 1) * size
  const shown = rows.slice(start, start + size)

  React.useEffect(() => {
    if (box.current) box.current.scrollTop = 0
  }, [page, size])

  const go = (nextPage: number, nextSize = size) => {
    update({ page: nextPage > 1 ? String(nextPage) : undefined, size: nextSize === DEFAULT_SIZE ? undefined : String(nextSize) }, true)
    // 整页滚动时（手机、矮窗口），翻页后回到表格开头
    if (box.current && box.current.scrollHeight <= box.current.clientHeight) box.current.scrollIntoView({ block: "start" })
  }

  return (
    <Card className={cn("gap-0 py-0 roomy:min-h-0", pages > 1 && "roomy:flex-1")}>
      <Table containerRef={box} containerClassName="roomy:min-h-0 roomy:flex-1 roomy:overflow-y-auto" className="border-separate border-spacing-0">
        <TableHeader className="sticky top-0 z-20">
          <TableRow className="hover:bg-transparent">
            {columns.map((c, i) => <TableHead key={c.key} className={cn("border-b bg-card", pin(i, columns.length, c.key), c.className)}>{c.title}</TableHead>)}
          </TableRow>
        </TableHeader>
        <TableBody>
          {shown.map((row) => (
            <TableRow key={rowKey(row)} className="group/row last:[&>td]:border-b-0">
              {columns.map((c, i) => <TableCell key={c.key} className={cn("h-[3.25rem] border-b bg-card py-2.5 transition-colors group-hover/row:bg-row-hover", pin(i, columns.length, c.key), c.className)}>{c.cell(row)}</TableCell>)}
            </TableRow>
          ))}
        </TableBody>
      </Table>
      {rows.length === 0 ? (
        <Empty className="py-16"><EmptyHeader><EmptyTitle>{empty.title}</EmptyTitle>{empty.description && <EmptyDescription>{empty.description}</EmptyDescription>}</EmptyHeader></Empty>
      ) : (
        <Pager total={rows.length} unit={unit} page={page} pages={pages} size={size} start={start} onGo={go} />
      )}
    </Card>
  )
}

const pin = (index: number, count: number, key: string) => (index === 0 ? "md:sticky md:left-0 md:z-10" : index === count - 1 && key === "menu" ? "md:sticky md:right-0 md:z-10 md:shadow-[-10px_0_10px_-2px_var(--card)]" : undefined)

/** 固定 7 个位置，翻页时按钮不会左右跳。 */
function slots(page: number, pages: number): (number | "…")[] {
  const range = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => from + i)
  if (pages <= 7) return range(1, pages)
  if (page <= 4) return [...range(1, 5), "…", pages]
  if (page >= pages - 3) return [1, "…", ...range(pages - 4, pages)]
  return [1, "…", page - 1, page, page + 1, "…", pages]
}

function Pager({ total, unit, page, pages, size, start, onGo }: {
  total: number; unit: string; page: number; pages: number; size: number; start: number
  onGo: (page: number, size?: number) => void
}) {
  return (
    <div className="flex min-h-14 shrink-0 flex-wrap items-center gap-x-6 gap-y-3 border-t px-5 py-2.5 text-sm text-muted-foreground tabular-nums">
      <span>共 {total} {unit}{pages > 1 && `，当前第 ${start + 1}–${Math.min(total, start + size)}`}</span>
      {total > Math.min(...SIZES) && (
        <div className="flex flex-wrap items-center gap-x-6 gap-y-3 sm:ml-auto">
          <SimpleSelect size="sm" aria-label="每页条数" className="w-fit" value={String(size)} options={SIZES.map((n) => ({ value: String(n), label: `每页 ${n} 条` }))}
            onChange={(v) => onGo(Math.floor(start / Number(v)) + 1, Number(v))} />
          {pages > 1 && (
            <nav aria-label="分页" className="flex items-center gap-1">
              <Button variant="ghost" size="icon-sm" aria-label="上一页" disabled={page === 1} onClick={() => onGo(page - 1)}><ChevronLeftIcon /></Button>
              {slots(page, pages).map((n, i) => n === "…" ? <span key={`gap-${i}`} aria-hidden className="w-8 text-center">…</span> : (
                <Button key={n} variant={n === page ? "default" : "ghost"} size="sm" className="min-w-8 px-2 tabular-nums" aria-label={`第 ${n} 页`} aria-current={n === page ? "page" : undefined} onClick={() => onGo(n)}>{n}</Button>
              ))}
              <Button variant="ghost" size="icon-sm" aria-label="下一页" disabled={page === pages} onClick={() => onGo(page + 1)}><ChevronRightIcon /></Button>
            </nav>
          )}
          {pages > 7 && (
            <form className="hidden items-center gap-2 lg:flex" onSubmit={(e) => {
              e.preventDefault()
              const n = Math.trunc(Number(new FormData(e.currentTarget).get("page")))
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
