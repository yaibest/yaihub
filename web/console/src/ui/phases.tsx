// SPDX-License-Identifier: Apache-2.0
import type { Phase } from '../api/types.ts'
import { percent } from '../lib/format.ts'
import { Meter } from './basic.tsx'

export const PHASES: readonly (readonly [Phase, string])[] = [
  ['prepare_image', '准备镜像'],
  ['prepare_model', '准备模型'],
  ['preflight', '启动前检查'],
  ['create', '创建容器'],
  ['load', '加载权重'],
  ['ready', '就绪'],
  ['join', '加入网关'],
]
export const phaseLabel = (phase: Phase | undefined): string => PHASES.find(([key]) => key === phase)?.[1] ?? '等待开始'

/** 启动的 7 个阶段：之前的已完成，当前阶段显示进度，之后的还没开始。 */
export function PhaseSteps({ phase, progress, failed }: { phase?: Phase; progress?: number; failed?: boolean }) {
  const at = PHASES.findIndex(([key]) => key === phase)
  return (
    <ol className="phases" aria-label="启动阶段">
      {PHASES.map(([key, text], i) => {
        const current = i === at
        const value = i < at ? 1 : current ? (failed ? 1 : (progress ?? 0)) : 0
        return (
          <li key={key} className={current ? (failed ? 'failed' : 'now') : undefined} aria-current={current ? 'step' : undefined}>
            <Meter value={value} label={text} />
            <span>
              {i + 1} {text}
              {i < at && ' · 完成'}
              {current && (failed ? ' · 失败' : progress ? ` · ${percent(progress)}` : ' · 进行中')}
            </span>
          </li>
        )
      })}
    </ol>
  )
}
