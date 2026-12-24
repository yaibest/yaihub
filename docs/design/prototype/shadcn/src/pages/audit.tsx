import { DownloadIcon } from "lucide-react"
import { toast } from "sonner"
import { FilterSearch, FilterSelect, PageFill, PageHead, StatusBadge, Toolbar } from "@/components/common"
import { DataTable, type Column } from "@/components/data-table"
import { Button } from "@/components/ui/button"
import { audit, type AuditRow } from "@/data"
import { useQuery } from "@/lib/router"

const COLUMNS: Column<AuditRow>[] = [
  { key: "time", title: "时间", className: "tabular-nums", cell: (a) => a.time },
  { key: "actor", title: "用户", className: "font-medium", cell: (a) => a.actor },
  { key: "action", title: "操作", cell: (a) => a.action },
  { key: "object", title: "对象", cell: (a) => a.object },
  { key: "detail", title: "详情", className: "max-w-40 2xl:max-w-96 truncate text-muted-foreground", cell: (a) => a.detail || "—" },
  { key: "status", title: "结果", cell: (a) => (a.status < 400 ? <StatusBadge tone="good">成功</StatusBadge> : <StatusBadge tone="critical">被拒绝（{a.status}）</StatusBadge>) },
  { key: "source", title: "来源地址", className: "text-muted-foreground tabular-nums", cell: (a) => a.source },
]
const same = (list: string[]) => [...new Set(list)].map((x) => ({ value: x, label: x }))

export function AuditPage() {
  const { params } = useQuery()
  const text = (params.get("q") ?? "").trim().toLowerCase()
  const actor = params.get("actor")
  const result = params.get("result")
  const rows = audit.filter((a) =>
    (!actor || a.actor === actor) && (!result || (result === "ok") === a.status < 400) && `${a.action} ${a.object} ${a.detail}`.toLowerCase().includes(text))
  return (
    <>
      <PageHead title="审计日志" description="谁在什么时候改了什么。保留 200 天，不能修改或删除。">
        <Button variant="outline" onClick={() => toast("样板里没有做导出")}><DownloadIcon data-icon="inline-start" />导出</Button>
      </PageHead>
      <PageFill>
        <Toolbar>
          <FilterSearch label="搜索操作、对象、详情" />
          <FilterSelect name="actor" all="全部用户" options={same(audit.map((a) => a.actor))} />
          <FilterSelect name="result" all="全部结果" options={[{ value: "ok", label: "成功" }, { value: "denied", label: "被拒绝" }]} />
        </Toolbar>
        <DataTable rows={rows} columns={COLUMNS} rowKey={(a) => String(a.id)} unit="条记录" empty={{ title: "没有符合条件的记录", description: "换个关键字，或者放宽筛选条件。" }} />
      </PageFill>
    </>
  )
}
