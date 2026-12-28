// SPDX-License-Identifier: Apache-2.0
// 部署列表的表格，和创建部署的共用步骤。
import type { ReactNode } from 'react'
import { api } from '../api/client.ts'
import type { Deployment, DeploymentInput, Service } from '../api/types.ts'
import { copyHref } from '../lib/hub.ts'
import { kindLabel, num } from '../lib/format.ts'
import { layoutText } from '../lib/layout.ts'
import { go, href } from '../lib/router.ts'
import { autoscaleText } from './autoscale.tsx'
import { MenuItem, Meter, RowMenu, seriesClass } from './basic.tsx'
import { act, errorText, toast, withShared } from './dialog.tsx'
import { useProjectScope } from './project.tsx'
import { DEPLOYMENT_STATUS, NEAR_LIMIT, Status } from './status.tsx'
import { ListTable } from './table.tsx'

/** 余量来自压测得出的容量档案；没有压测过就没有余量，只看引擎信号。 */
export const headroomText = (d: Pick<Deployment, 'headroom'>): string => (d.headroom === undefined ? '未压测' : d.headroom < 0 ? `超出 ${num(-d.headroom)}%` : `${num(d.headroom)}%`)

/** 创建部署；serviceName 不为空时顺带建一个同名服务。成功后打开部署详情。 */
export async function createDeployment(input: DeploymentInput, serviceName: string, services: readonly Service[], join: readonly string[] = []): Promise<void> {
  const ok = await act(() => withShared((confirmShared) => api('post', '/deployments', { body: { ...input, confirmShared } })), `已创建部署 ${input.name}`)
  if (!ok) return
  const failed = (what: string) => (e: unknown) => toast(`部署已创建，但${what}：${errorText(e)}`, 7000)
  if (serviceName) {
    // 服务已经存在时不改它的分流，只提示用户去“服务”页调整
    if (services.some((s) => s.name === serviceName)) toast(`服务 ${serviceName} 已存在，没有改动它的分流。可以到“服务”页把新部署加进去。`, 7000)
    else await api('post', '/services', { body: { name: serviceName, project: input.project, spec: { targets: [{ deployment: input.name, weight: 100 }] } } }).catch(failed(`服务 ${serviceName} 创建失败`))
  }
  for (const s of services.filter((x) => join.includes(x.name))) {
    const spec = { ...s.spec, targets: [...s.spec.targets, { deployment: input.name, weight: 0 }] }
    await api('put', '/services/{name}', { path: { name: s.name }, body: { name: s.name, version: s.version, project: s.project, spec } }).catch(failed(`没能加进服务 ${s.name}`))
  }
  go(href('deployments', input.name))
}

export function DeploymentTable({ items, empty }: { items: readonly Deployment[]; empty: ReactNode }) {
  const { many } = useProjectScope()
  return (
    <ListTable items={items} unit="个部署" empty={empty} head={
      <tr><th>部署</th><th>状态</th><th>副本</th><th>余量</th><th>容量信号</th><th>类型</th><th>引擎</th><th>每副本</th>{many && <th>项目</th>}<th>服务</th><th><span className="sr-only">操作</span></th></tr>
    }>
      {(d) => (
        <tr key={d.name} className="click" onClick={(e) => !(e.target as Element).closest('a, button') && go(href('deployments', d.name))}>
          <td>
            <div className="flex items-center gap-4">
              <i aria-hidden className={`swatch h-9! w-1! ${seriesClass(d.color)}`} />
              <div className="flex flex-col"><a className="entity" href={href('deployments', d.name)}>{d.name}</a><span className="small muted">{d.spec.model.id}</span></div>
            </div>
          </td>
          <td><Status info={DEPLOYMENT_STATUS[d.state]} /></td>
          <td className="digits">{d.ready} / {d.replicas}{d.autoscale && <div className="small muted">{autoscaleText(d.autoscale)}</div>}{d.warmStandby ? <div className="small muted">温备 {d.warmReady ?? 0} / {d.warmStandby}</div> : null}</td>
          <td className="digits">{d.headroom === undefined ? <span className="muted">{headroomText(d)}</span> : (
            <div className="flex w-28 items-center gap-3"><div className="flex-1"><Meter value={d.headroom / 100} label="余量" /></div><span className="w-10 text-right">{headroomText(d)}</span></div>
          )}</td>
          <td>{d.nearLimit ? <span title={d.nearLimitReason}><Status info={NEAR_LIMIT} /></span> : <span className="muted">{d.ready ? '正常' : '—'}</span>}</td>
          <td>{kindLabel(d.kind)}</td>
          <td className="nowrap">{d.spec.engine} <span className="muted">{d.spec.image ? '指定镜像' : d.spec.engineVersion}</span></td>
          <td className="nowrap">{layoutText(d.spec.resources)}</td>
          {many && <td>{d.project}</td>}
          <td>{d.services?.length || d.fallbackFor?.length ? <span className="flex gap-1.5">{d.services?.map((s) => <span className="tag" key={s}>{s}</span>)}{d.fallbackFor?.map((s) => <span className="tag muted" key={`~${s}`}>{s} 的备用</span>)}</span> : <span className="muted">未关联</span>}</td>
          <td className="actions">
            <RowMenu name={d.name}>
              <MenuItem need="deployment.write" to={copyHref(d.name)}>复制</MenuItem>
              <MenuItem need="deployment.write" to={href('deploy-edit', d.name)}>编辑</MenuItem>
            </RowMenu>
          </td>
        </tr>
      )}
    </ListTable>
  )
}
