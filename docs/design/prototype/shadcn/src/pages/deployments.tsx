import { PlusIcon } from "lucide-react"
import { toast } from "sonner"
import { FilterSearch, FilterSelect, PageFill, PageHead, RowMenu, StatusBadge, Toolbar } from "@/components/common"
import { DataTable, type Column } from "@/components/data-table"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Progress } from "@/components/ui/progress"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { deployments, PROJECTS, seriesOf, type Deployment } from "@/data"
import { useQuery } from "@/lib/router"
import { cn } from "@/lib/utils"

const soon = (what: string) => () => toast(`样板里没有做“${what}”`)
const None = ({ children }: { children: string }) => <span className="text-muted-foreground">{children}</span>

const COLUMNS: Column<Deployment>[] = [
  { key: "name", title: "部署", cell: (d) => (
    <div className="flex items-center gap-4">
      <i aria-hidden className={cn("h-9 w-1 shrink-0 rounded-full", seriesOf(d.name))} />
      <div className="flex flex-col">
        <button type="button" className="w-fit rounded-sm text-sm font-medium outline-none hover:underline focus-visible:ring-3 focus-visible:ring-ring/50" onClick={soon("部署详情")}>{d.name}</button>
        <span className="text-[13px] text-muted-foreground">{d.model}</span>
      </div>
    </div>
  ) },
  { key: "state", title: "状态", cell: (d) => {
    const state = <><StatusBadge tone={d.tone}>{d.state}</StatusBadge>{d.note && d.tone === "good" && <StatusBadge tone="warn">接近上限</StatusBadge>}</>
    return d.note ? (
      <Tooltip>
        <TooltipTrigger render={<button type="button" className="flex flex-col items-start gap-0.5 rounded-sm outline-none focus-visible:ring-3 focus-visible:ring-ring/50" />}>{state}</TooltipTrigger>
        <TooltipContent>{d.note}</TooltipContent>
      </Tooltip>
    ) : state
  } },
  { key: "replicas", title: "副本", className: "tabular-nums", cell: (d) => <>{d.ready} / {d.total}{d.warm && <div className="text-[13px] text-muted-foreground">{d.warm}</div>}</> },
  { key: "headroom", title: "余量", cell: (d) => d.headroom === undefined ? <None>未压测</None> : (
    <div className="flex w-28 items-center gap-3"><Progress value={d.headroom} aria-label={`余量 ${d.headroom}%`} className="flex-1" /><span className="w-9 text-right tabular-nums">{d.headroom}%</span></div>
  ) },
  { key: "kind", title: "类型", cell: (d) => d.kind },
  { key: "engine", title: "引擎", cell: (d) => <>{d.engine} <None>{d.version}</None></> },
  { key: "layout", title: "每副本", cell: (d) => d.layout },
  { key: "services", title: "服务", cell: (d) => d.services.length ? <div className="flex gap-1.5">{d.services.map((s) => <Badge key={s} variant="secondary">{s}</Badge>)}</div> : <None>未关联</None> },
  { key: "menu", title: <span className="sr-only">操作</span>, className: "w-16 text-right", cell: (d) => (
    <RowMenu name={d.name} items={[["编辑", soon("编辑部署")], ["查看日志", soon("日志")], ["重启", soon("重启")]]} onDelete={soon("删除部署")} />
  ) },
]

export function DeploymentsPage() {
  const { params, update } = useQuery()
  const text = (params.get("q") ?? "").trim().toLowerCase()
  const project = params.get("project")
  const view = params.get("view") ?? "all"
  const attention = deployments.filter((d) => d.note)
  const rows = (view === "attention" ? attention : deployments).filter((d) => (!project || d.project === project) && `${d.name} ${d.model}`.toLowerCase().includes(text))
  return (
    <>
      <PageHead title="部署" description={`${deployments.length} 个部署，${attention.length} 个需要处理。`}>
        <Button onClick={soon("新建部署")}><PlusIcon data-icon="inline-start" />新建部署</Button>
      </PageHead>
      <PageFill>
        <Toolbar>
          <FilterSearch label="搜索名字或模型" />
          <FilterSelect name="project" all="全部项目" options={PROJECTS.map((p) => ({ value: p, label: p }))} />
          <Tabs className="sm:ml-auto" value={view} onValueChange={(v) => update({ view: v === "all" ? undefined : String(v), page: undefined })}>
            <TabsList>
              <TabsTrigger value="all">全部</TabsTrigger>
              <TabsTrigger value="attention">需要处理 <span className="text-muted-foreground tabular-nums">{attention.length}</span></TabsTrigger>
            </TabsList>
          </Tabs>
        </Toolbar>
        <DataTable rows={rows} columns={COLUMNS} rowKey={(d) => d.name} unit="个部署" empty={{ title: "没有符合条件的部署", description: "换个关键字，或者选“全部项目”。" }} />
      </PageFill>
    </>
  )
}
