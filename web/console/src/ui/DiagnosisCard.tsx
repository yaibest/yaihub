// SPDX-License-Identifier: Apache-2.0
// 失败诊断卡片：原因 → 关键日志 → 处理建议 → 操作。
import { SquareTerminal } from 'lucide-react'
import { api } from '../api/client.ts'
import type { Deployment, Replica } from '../api/types.ts'
import { applySuggestion, suggestionChanges } from '../lib/args.ts'
import { href } from '../lib/router.ts'
import { Ago, Btn, Callout, LinkBtn } from './basic.tsx'
import { act, saveDeployment, withDowntime } from './dialog.tsx'
import { phaseLabel } from './phases.tsx'
import { REPLICA_STATUS } from './status.tsx'

/** 按建议改配置：提交一份新修订。 */
export const retryWithSuggestion = (deployment: Deployment, replica: Replica) =>
  saveDeployment(Boolean(deployment.spec.resources?.memoryBudget), (flags) => {
    const suggestion = replica.diagnosis?.suggestion
    return api('put', '/deployments/{name}', {
      path: { name: deployment.name },
      body: {
        name: deployment.name,
        version: deployment.version,
        replicas: deployment.replicas,
        priority: deployment.priority,
        warmStandby: deployment.warmStandby,
        spec: suggestion ? applySuggestion(deployment.spec, suggestion) : deployment.spec,
        ...flags,
      },
    })
  })

export function DiagnosisCard({ deployment, replica }: { deployment: Deployment; replica: Replica }) {
  const d = replica.diagnosis
  const running = replica.state !== 'failed'
  const retry = () =>
    act(
      () => withDowntime((allowDowntime) =>
        api('post', '/deployments/{name}/actions', { path: { name: deployment.name }, body: { action: 'retry', allowDowntime } })),
      '已开始重试',
    )
  const changes = d?.suggestion ? suggestionChanges(deployment.spec, d.suggestion) : []
  return (
    <Callout
      tone={running ? 'warn' : 'critical'}
      status={running ? undefined : REPLICA_STATUS.failed}
      title={`副本 #${replica.index} ${running ? '上次失败，正在重试' : '失败'}：${d?.title ?? replica.reason ?? '原因未知'}`}
    >
      <div className="small muted">
        {[
          d?.phase && `失败阶段：${phaseLabel(d.phase)}`,
          d?.exitCode !== undefined && `退出码 ${d.exitCode}`,
          d?.attempts !== undefined && `已尝试 ${d.attempts} 次`,
          `节点 ${replica.members.map((m) => m.node).join('、') || '未分配'}`,
        ].filter(Boolean).join(' · ')}
        {d?.at && <> · <Ago at={d.at} /></>}
      </div>
      {d && (
        <>
          {d.matched && d.matched.length > 0 && <><h4>关键日志</h4><pre>{d.matched.join('\n')}</pre></>}
          <h4>处理建议</h4>
          <p>{d.advice}</p>
          {changes.length > 0 && <p className="small muted">一键重试会改动：{changes.join('；')}</p>}
          {d.log && d.log.length > 0 && (
            <details className="mt"><summary>失败前的日志（{d.log.length} 行）</summary><pre className="log mt min-h-0">{d.log.join('\n')}</pre></details>
          )}
        </>
      )}
      <div className="row mt">
        {d?.suggestion ? (
          <>
            <Btn kind="primary" need="deployment.write" onClick={() => act(() => retryWithSuggestion(deployment, replica), '已按建议修改并重试')}>
              {d.suggestion.label}
            </Btn>
            <Btn need="deployment.write" onClick={retry}>不修改，直接重试</Btn>
          </>
        ) : <Btn kind="primary" need="deployment.write" onClick={retry}>重试</Btn>}
        <LinkBtn icon={SquareTerminal} to={`${href('deployments', deployment.name, 'logs')}?replica=${encodeURIComponent(replica.id)}`}>查看完整日志</LinkBtn>
      </div>
    </Callout>
  )
}
