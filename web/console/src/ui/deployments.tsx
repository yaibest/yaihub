// SPDX-License-Identifier: Apache-2.0
// 部署列表的表格。
import type { ReactNode } from 'react'
import type { Deployment } from '../api/types.ts'
import { kindLabel, num } from '../lib/format.ts'
import { layoutText } from '../lib/layout.ts'
import { go, href } from '../lib/router.ts'
import { Meter, seriesClass } from './basic.tsx'
import { useProjectScope } from './project.tsx'
import { DEPLOYMENT_STATUS, NEAR_LIMIT, Status } from './status.tsx'
import { ListTable } from './table.tsx'

/** 余量来自压测得出的容量档案；没有压测过就没有余量，只看引擎信号。 */
export const headroomText = (d: Pick<Deployment, 'headroom'>): string => (d.headroom === undefined ? '未压测' : d.headroom < 0 ? `超出 ${num(-d.headroom)}%` : `${num(d.headroom)}%`)

export function DeploymentTable({ items, empty }: { items: readonly Deployment[]; empty: ReactNode }) {
  const { many } = useProjectScope()
  return (
    <ListTable items={items} unit="个部署" empty={empty} head={
      <tr><th>部署</th><th>状态</th><th>副本</th><th>余量</th><th>容量信号</th><th>类型</th><th>引擎</th><th>每副本</th>{many && <th>项目</th>}<th>服务</th></tr>
    }>
      {(d) => (
        <tr key={d.name} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('deployments', d.name))}>
          <td>
            <div className="flex items-center gap-4">
              <i aria-hidden className={`swatch h-9! w-1! ${seriesClass(d.color)}`} />
              <div className="flex flex-col"><a className="entity" href={href('deployments', d.name)}>{d.name}</a><span className="small muted">{d.spec.model.id}</span></div>
            </div>
          </td>
          <td><Status info={DEPLOYMENT_STATUS[d.state]} /></td>
          <td className="digits">{d.ready} / {d.replicas}{d.warmStandby ? <div className="small muted">温备 {d.warmReady ?? 0} / {d.warmStandby}</div> : null}</td>
          <td className="digits">{d.headroom === undefined ? <span className="muted">{headroomText(d)}</span> : (
            <div className="flex w-28 items-center gap-3"><div className="flex-1"><Meter value={d.headroom / 100} label="余量" /></div><span className="w-10 text-right">{headroomText(d)}</span></div>
          )}</td>
          <td>{d.nearLimit ? <span title={d.nearLimitReason}><Status info={NEAR_LIMIT} /></span> : <span className="muted">{d.ready ? '正常' : '—'}</span>}</td>
          <td>{kindLabel(d.kind)}</td>
          <td className="nowrap">{d.spec.engine} <span className="muted">{d.spec.image ? '指定镜像' : d.spec.engineVersion}</span></td>
          <td className="nowrap">{layoutText(d.spec.resources)}</td>
          {many && <td>{d.project}</td>}
          <td>{d.services?.length ? <span className="flex gap-1.5">{d.services.map((s) => <span className="tag" key={s}>{s}</span>)}</span> : <span className="muted">未关联</span>}</td>
        </tr>
      )}
    </ListTable>
  )
}
