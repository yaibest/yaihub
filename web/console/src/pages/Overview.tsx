// SPDX-License-Identifier: Apache-2.0
// 总览：标题写结论，一屏看完指标、需要处理的事项、加速卡、部署和最近事件。
import { cn } from 'cn'
import { ChevronRightIcon, PlusIcon, WrenchIcon } from 'lucide-react'
import type { ReactNode } from 'react'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { api } from '../api/client.ts'
import { useDeployments, useNodes } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Attention, Deployment, Device, Node, Overview, PlatformEvent } from '../api/types.ts'
import { busy, clock } from '../lib/format.ts'
import { go, href, objectHref } from '../lib/router.ts'
import { Ago, DeploymentName, Empty, LinkBtn, Load, Meter, PageHead, Panel, seriesClass } from '../ui/basic.tsx'
import { headroomText } from '../ui/deployments.tsx'
import { Metric, Metrics, TrendMetric } from '../ui/metric.tsx'
import { ExpiringKeys } from './MyKeys.tsx'
import { DEPLOYMENT_STATUS, deviceStatus, LEVEL_STATUS, nodeStatus, Status, StatusIcon } from '../ui/status.tsx'

const objectName = (object: string) => (object === 'directory' ? 'LDAP 核对' : object.slice(object.indexOf('/') + 1))

/** brief：说明只占一行，放在总览里；全文在通知弹窗里看。 */
export function AttentionList({ items, brief }: { items: readonly Attention[]; brief?: boolean }) {
  return (
    <ul className="flex flex-1 flex-col">
      {items.map((item, i) => {
        const to = objectHref(item.object)
        const row = (
          <>
            <StatusIcon info={LEVEL_STATUS[item.level]} size={18} />
            <span className="flex min-w-0 flex-1 flex-col gap-0.5"><span><b className="font-medium">{objectName(item.object)}</b> {item.title}</span><span className={cn('text-[13px] text-muted-foreground', brief && 'sm:truncate')} title={brief ? item.message : undefined}>{item.message}</span></span>
            {item.since && <span className="hidden shrink-0 text-[13px] text-muted-foreground sm:block"><Ago at={item.since} /></span>}
          </>
        )
        const look = 'event flex min-w-0 flex-1 items-center gap-3.5 px-5 py-2'
        return (
          <li key={`${item.object}-${i}`} className="flex flex-1 border-t first:border-t-0">
            {to
              ? <a href={to} className={cn(look, 'outline-none hover:bg-row-hover focus-visible:bg-row-hover')}>{row}<ChevronRightIcon aria-hidden className="size-4 text-muted-foreground" /></a>
              : <div className={look}>{row}</div>}
          </li>
        )
      })}
    </ul>
  )
}

export function EventList({ items }: { items: readonly PlatformEvent[] }) {
  if (items.length === 0) return <Empty>还没有事件</Empty>
  return (
    <ul className="flex flex-1 flex-col">
      {items.map((event) => {
        const to = objectHref(event.object)
        return (
          <li key={event.id} className="event flex flex-1 items-center gap-3 border-t px-5 py-2 first:border-t-0">
            <StatusIcon info={LEVEL_STATUS[event.level]} />
            <span className="min-w-0 flex-1 truncate" title={event.message}>{to ? <a className="entity" href={to}>{objectName(event.object)}</a> : <b className="font-medium">{objectName(event.object)}</b>} <span className="text-muted-foreground">{event.message}</span></span>
            <span className="shrink-0 text-[13px] text-muted-foreground tabular-nums">{event.actor && `${event.actor}，`}<time title={new Date(event.time).toLocaleString('zh-CN')}>{clock(Date.parse(event.time) / 1000)}</time></span>
          </li>
        )
      })}
    </ul>
  )
}

/** 标题直接写结论。 */
export function headline(data: Pick<Overview, 'attention' | 'replicasWanted' | 'nodes'>): string {
  if (data.attention.length) return `${data.attention.length} 件事需要处理`
  if (Object.values(data.nodes).reduce((a, b) => a + b, 0) === 0) return '先添加一台节点'
  if (data.replicasWanted === 0) return '节点已就绪，可以部署模型了'
  return '一切正常'
}

const More = ({ to, children }: { to: string; children: ReactNode }) => (
  <a className="inline-flex items-center gap-0.5 rounded-sm outline-none hover:text-foreground focus-visible:ring-3 focus-visible:ring-ring/50" href={to}>{children}<ChevronRightIcon className="size-4" aria-hidden /></a>
)

export function OverviewPage() {
  const overview = useQuery('overview', () => api('get', '/overview'))
  const deployments = useDeployments()
  const nodes = useNodes()
  return (
    <Load query={overview}>
      {(data) => {
        const total = Object.values(data.nodes).reduce((a, b) => a + b, 0)
        return (
          <>
            <PageHead title={headline(data)} sub={`${data.replicasWanted} 个副本里 ${data.replicasReady} 个正常，${total} 台节点里 ${data.nodes.online ?? 0} 台在线。`}>
              <LinkBtn to={href('nodes') + '?add=1'} icon={PlusIcon} need="node.add">添加节点</LinkBtn>
              <LinkBtn to={href('hub')} icon={PlusIcon} kind="primary" need="deployment.write">新建部署</LinkBtn>
            </PageHead>
            <ExpiringKeys />
            <Metrics>
              <TrendMetric label="推理请求" series={data.requests} unit="次/秒" />
              <TrendMetric label="P95 首 token" series={data.ttft} unit="ms" />
              <TrendMetric label="错误" series={data.errors} unit="次" />
              <Metric label="加速卡在用" value={data.devicesUsed} unit={`/ ${data.devices} 张`} foot={`${data.devices - data.devicesUsed} 张空闲或不可用`}>
                <div className="max-w-30 min-w-0 flex-1"><Meter value={data.devices ? data.devicesUsed / data.devices : 0} label="加速卡占用" /></div>
              </Metric>
            </Metrics>
            <div className="cols stretch shrink-0">
              <Panel title={data.attention.length ? '需要处理' : '最近事件'} flush>
                <div className="flex h-full flex-col lg:max-h-[21rem] lg:overflow-y-auto">
                  {data.attention.length ? <AttentionList items={data.attention} brief /> : <EventList items={data.events.slice(0, 6)} />}
                </div>
              </Panel>
              <Panel title="加速卡" flush more={<More to={href('nodes')}>全部节点</More>}>
                <Load query={nodes}>{(items) => (items.length ? <NodeRacks nodes={items} deployments={deployments.data ?? []} /> : <Empty>还没有节点</Empty>)}</Load>
              </Panel>
            </div>
            <div className={cn('cols stretch shrink-0', data.attention.length === 0 && 'grid-cols-1!')}>
              <Panel title="部署" flush more={<More to={href('deployments')}>全部部署</More>}>
                <Load query={deployments}>{(items) => (items.length ? <Brief items={items.slice(0, 5)} /> : <Empty>还没有部署</Empty>)}</Load>
              </Panel>
              {data.attention.length > 0 && <Panel title="最近事件" flush><div className="flex h-full flex-col"><EventList items={data.events.slice(0, 5)} /></div></Panel>}
            </div>
          </>
        )
      }}
    </Load>
  )
}

function Brief({ items }: { items: readonly Deployment[] }) {
  return (
    <div className="data-table [&_td]:py-2 [&_th]:h-9">
      <table>
        <thead><tr><th>名字</th><th>状态</th><th>副本</th><th>余量</th></tr></thead>
        <tbody>
          {items.map((d) => (
            <tr key={d.name} className="click hover:bg-row-hover" onClick={(e) => !(e.target as Element).closest('a') && go(href('deployments', d.name))}>
              <td><DeploymentName name={d.name} color={d.color} /></td>
              <td><Status info={DEPLOYMENT_STATUS[d.state]} /></td>
              <td className="digits">{d.ready} / {d.replicas}</td>
              <td className={cn('digits', d.headroom === undefined && 'muted')}>{headroomText(d)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

/** 一行一台节点，一格一张卡，颜色是上面的部署。 */
export function NodeRacks({ nodes, deployments }: { nodes: readonly Node[]; deployments: readonly Deployment[] }) {
  const most = Math.max(8, ...nodes.map((n) => n.devices.length))
  const colors = new Map(deployments.map((d) => [d.name, d.color]))
  const placed = deployments.filter((d) => nodes.some((n) => n.devices.some((x) => x.deployment === d.name)))
  return (
    <div className="flex h-full flex-col justify-between gap-4 px-5 py-3.5">
      <div className="flex max-h-64 flex-1 flex-col justify-around gap-2.5 overflow-y-auto">
        {nodes.map((node) => (
          <div key={node.name} className="flex h-6 shrink-0 items-center gap-3">
            <a className="entity w-20 shrink-0 truncate" title={node.name} href={href('nodes', node.name)}>{node.name}</a>
            <div className="grid flex-1 gap-1" style={{ gridTemplateColumns: `repeat(${most}, minmax(0, 1fr))` }}>
              {node.devices.map((d) => <DeviceCell key={d.uuid} node={node} device={d} color={d.deployment ? colors.get(d.deployment) : undefined} />)}
            </div>
            <span className="flex w-20 shrink-0 justify-end">
              {node.state === 'online' && !node.cordoned ? <span className="text-[13px] text-muted-foreground tabular-nums">{node.devices.filter(busy).length} / {node.devices.length}</span> : <Status info={nodeStatus(node)} />}
            </span>
          </div>
        ))}
      </div>
      {placed.length > 0 && (
        <ul className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
          {placed.map((d) => <li key={d.name} className="flex items-center gap-1.5"><i aria-hidden className={`swatch ${seriesClass(d.color)}`} />{d.name}</li>)}
        </ul>
      )}
    </div>
  )
}

function DeviceCell({ node, device: d, color }: { node: Node; device: Device; color?: number }) {
  const lost = node.state === 'lost'
  const health = deviceStatus(d)
  const bad = health.tone === 'critical'
  const label = [
    `${node.name} 卡 ${d.index}`,
    d.model,
    lost ? `状态未知${d.deployment ? `，之前是 ${d.deployment}` : ''}` : (d.deployment ?? (d.hidden ? '其他项目在用' : bad ? '不可用' : '空闲')),
    health.tone !== 'good' && !lost && health.text,
  ].filter(Boolean).join('，')
  return (
    <Tooltip>
      <TooltipTrigger render={
        <button type="button" aria-label={label} className={cn(
          'cell flex h-5 items-center justify-center rounded-[4px] outline-none focus-visible:ring-3 focus-visible:ring-ring',
          d.deployment || d.hidden ? `used ${seriesClass(color)}` : 'bg-muted inset-ring inset-ring-border',
          (lost || node.state === 'maintenance') && !bad && 'opacity-45',
        )} />
      }>{bad && <WrenchIcon className="tone-critical size-3" />}</TooltipTrigger>
      <TooltipContent>{label}</TooltipContent>
    </Tooltip>
  )
}
