import * as React from "react"
import { ChevronRightIcon, PlusIcon, WrenchIcon } from "lucide-react"
import { toast } from "sonner"
import { PageBody, PageHead, StatusBadge, ToneIcon } from "@/components/common"
import { Spark } from "@/components/spark"
import { Button } from "@/components/ui/button"
import { Card, CardAction, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Progress } from "@/components/ui/progress"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { CLUSTER, clusterNodes, deployments, EVENTS, ISSUES, seriesOf, TRENDS, type ClusterNode, type Device } from "@/data"
import { cn } from "@/lib/utils"
import { href } from "@/nav"

const soon = (what: string) => () => toast(`样板里没有做“${what}”`)

export function OverviewPage() {
  const ready = deployments.reduce((n, d) => n + d.ready, 0)
  const total = deployments.reduce((n, d) => n + d.total, 0)
  return (
    <>
      <PageHead title={`${ISSUES.length} 件事需要处理`} description={`${total} 个副本里 ${ready} 个正常，${CLUSTER.nodes} 台节点里 ${CLUSTER.online} 台在线。`}>
        <Button variant="outline" onClick={soon("添加节点")}><PlusIcon data-icon="inline-start" />添加节点</Button>
        <Button onClick={soon("新建部署")}><PlusIcon data-icon="inline-start" />新建部署</Button>
      </PageHead>
      <PageBody className="gap-4 pb-4">
        <Card className="shrink-0 py-0">
          <dl className="grid sm:grid-cols-2 xl:grid-cols-4">
            <Metric label="推理请求" unit="次/秒" points={TRENDS.requests} />
            <Metric label="P95 首 token" unit="毫秒" points={TRENDS.ttft} digits={0} />
            <Metric label="错误" unit="次/分钟" points={TRENDS.errors} />
            <MetricCell label="加速卡在用" value={String(CLUSTER.used)} unit={`/ ${CLUSTER.total} 张`} foot={`${CLUSTER.total - CLUSTER.used} 张空闲或不可用`}>
              <Progress value={(CLUSTER.used / CLUSTER.total) * 100} aria-label={`加速卡用了 ${CLUSTER.used} 张，共 ${CLUSTER.total} 张`} className="max-w-30 min-w-0 flex-1" />
            </MetricCell>
          </dl>
        </Card>
        <div className="grid gap-4 lg:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
          <Section title="需要处理">
            <ul className="flex flex-1 flex-col">
              {ISSUES.map((i) => (
                <li key={i.title} className="flex flex-1 border-t">
                  <a href={href(i.page)} className="flex min-w-0 flex-1 items-center gap-3.5 px-5 py-2 outline-none hover:bg-row-hover focus-visible:bg-row-hover">
                    <ToneIcon tone={i.tone} className="size-[18px]" />
                    <span className="flex min-w-0 flex-1 flex-col gap-0.5"><span className="font-medium">{i.title}</span><span className="text-[13px] text-muted-foreground sm:truncate">{i.detail}</span></span>
                    <span className="hidden shrink-0 text-[13px] text-muted-foreground sm:block">{i.since}</span>
                    <ChevronRightIcon aria-hidden className="size-4 shrink-0 text-muted-foreground" />
                  </a>
                </li>
              ))}
            </ul>
          </Section>
          <Section title="加速卡" more={["全部节点", "nodes"]}>
            <div className="flex flex-1 flex-col justify-between gap-4 border-t px-5 py-3.5">
              <div className="flex flex-1 flex-col justify-around gap-2.5">{clusterNodes.map((n) => <NodeRow key={n.name} node={n} />)}</div>
              <ul className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
                {deployments.filter((d) => clusterNodes.some((n) => n.devices.some((x) => x.deployment === d.name))).map((d) => (
                  <li key={d.name} className="flex items-center gap-1.5"><i aria-hidden className={cn("size-2 rounded-[2px]", seriesOf(d.name))} />{d.name}</li>
                ))}
              </ul>
            </div>
          </Section>
        </div>
        <div className="grid gap-4 lg:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
          <Section title="部署" more={["全部部署", "deployments"]}>
            <div className="border-t">
              <Table>
                <TableHeader><TableRow className="hover:bg-transparent"><TableHead className="h-9">名字</TableHead><TableHead className="h-9">状态</TableHead><TableHead className="h-9">副本</TableHead><TableHead className="h-9">余量</TableHead></TableRow></TableHeader>
                <TableBody>
                  {deployments.slice(0, 5).map((d) => (
                    <TableRow key={d.name}>
                      <TableCell className="py-2"><span className="flex items-center gap-2.5 font-medium"><i aria-hidden className={cn("size-2 rounded-[2px]", seriesOf(d.name))} />{d.name}</span></TableCell>
                      <TableCell className="py-2"><StatusBadge tone={d.tone}>{d.state}</StatusBadge></TableCell>
                      <TableCell className="py-2 tabular-nums">{d.ready} / {d.total}</TableCell>
                      <TableCell className={cn("py-2 tabular-nums", d.headroom === undefined && "text-muted-foreground")}>{d.headroom === undefined ? "未压测" : `${d.headroom}%`}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          </Section>
          <Section title="最近事件">
            <ul className="flex flex-1 flex-col">
              {EVENTS.slice(0, 5).map((e) => (
                <li key={e.time} className="flex flex-1 items-center gap-3 border-t px-5 py-2">
                  <ToneIcon tone={e.tone} className="size-4" />
                  <span className="min-w-0 flex-1 truncate"><span className="font-medium">{e.object}</span> <span className="text-muted-foreground">{e.text}</span></span>
                  <span className="shrink-0 text-[13px] text-muted-foreground tabular-nums">{e.actor && `${e.actor}，`}{e.time}</span>
                </li>
              ))}
            </ul>
          </Section>
        </div>
      </PageBody>
    </>
  )
}

function Section({ title, more, children }: { title: string; more?: [string, string]; children: React.ReactNode }) {
  return (
    <Card className="gap-0 py-0">
      <CardHeader className="flex h-11 shrink-0 items-center justify-between">
        <CardTitle className="text-sm font-semibold">{title}</CardTitle>
        {more && <CardAction className="self-center"><Button variant="ghost" size="sm" className="-mr-3 text-muted-foreground" nativeButton={false} render={<a href={href(more[1])} />}>{more[0]}<ChevronRightIcon data-icon="inline-end" /></Button></CardAction>}
      </CardHeader>
      <CardContent className="flex flex-1 flex-col px-0">{children}</CardContent>
    </Card>
  )
}

function MetricCell({ label, value, unit, foot, children }: { label: string; value: string; unit: string; foot: string; children: React.ReactNode }) {
  return (
    <div className="flex items-center justify-between gap-4 border-t px-5 py-3 first:border-t-0 sm:nth-2:border-t-0 sm:even:border-l xl:border-t-0 xl:not-first:border-l">
      <div className="flex shrink-0 flex-col gap-1 whitespace-nowrap">
        <dt className="text-[13px] text-muted-foreground">{label}</dt>
        <dd className="flex items-baseline gap-1.5"><span className="font-heading text-[1.75rem] leading-8 font-semibold tracking-tight tabular-nums">{value}</span><span className="text-[13px] text-muted-foreground">{unit}</span></dd>
        <dd className="text-xs text-muted-foreground tabular-nums">{foot}</dd>
      </div>
      {children}
    </div>
  )
}

function Metric({ label, unit, points, digits = 1 }: { label: string; unit: string; points: number[]; digits?: number }) {
  const [active, setActive] = React.useState<number>()
  const show = (v = 0) => v.toFixed(digits)
  return (
    <MetricCell label={label} value={show(points[active ?? points.length - 1])} unit={unit} foot={active === undefined || active === points.length - 1 ? `近 1 小时 ${show(Math.min(...points))}–${show(Math.max(...points))}` : `${points.length - 1 - active} 分钟前`}>
      <Spark points={points} label={`${label}近 1 小时：最低 ${show(Math.min(...points))}，最高 ${show(Math.max(...points))} ${unit}`} active={active} onActive={setActive} />
    </MetricCell>
  )
}

/** 一行一台节点，一格一张卡。 */
function NodeRow({ node }: { node: ClusterNode }) {
  const used = node.devices.filter((d) => d.deployment).length
  return (
    <div className="flex h-6 items-center gap-3">
      <span className="w-14 shrink-0 font-medium">{node.name}</span>
      <div className="grid flex-1 grid-cols-8 gap-1">{node.devices.map((d, i) => <DeviceCell key={i} node={node} index={i} device={d} />)}</div>
      <span className="flex w-18 shrink-0 justify-end">{node.tone === "good" ? <span className="text-[13px] text-muted-foreground tabular-nums">{used} / {node.devices.length}</span> : <StatusBadge tone={node.tone}>{node.state}</StatusBadge>}</span>
    </div>
  )
}

function DeviceCell({ node, index, device }: { node: ClusterNode; index: number; device: Device }) {
  const down = node.tone !== "good"
  const label = [`${node.name} 卡 ${index}`, node.gpu, device.deployment ?? (device.fault || down ? "不可用" : "空闲"), device.note].filter(Boolean).join("，")
  const dim = down || device.note === "排空中" || device.note === "启动中" || device.note === "温备"
  return (
    <Tooltip>
      <TooltipTrigger render={
        <button type="button" aria-label={label} className={cn(
          "flex h-5 items-center justify-center rounded-[4px] outline-none focus-visible:ring-3 focus-visible:ring-ring",
          device.deployment ? seriesOf(device.deployment) : "bg-muted inset-ring inset-ring-border",
          dim && !device.fault && "opacity-45"
        )} />
      }>{device.fault && <WrenchIcon className="size-3 text-critical" />}</TooltipTrigger>
      <TooltipContent>{label}</TooltipContent>
    </Tooltip>
  )
}
