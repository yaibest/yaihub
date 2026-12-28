// SPDX-License-Identifier: Apache-2.0
// 指标条：几个指标合成一条。带趋势线的，鼠标移上去时数字换成那一刻的值。
import { useState, type ReactNode } from 'react'
import type { MetricSeries } from '../api/types.ts'
import { clock, duration, num } from '../lib/format.ts'
import { Spark, toPoints } from './chart.tsx'

export const Metrics = ({ children }: { children: ReactNode }) => <dl className="metrics shrink-0">{children}</dl>

export function Metric({ label, value, unit, foot, children }: { label: string; value: ReactNode; unit?: string; foot?: ReactNode; children?: ReactNode }) {
  return (
    <div className="metric">
      <div className="min-w-0 self-start">
        <dt className="text-[13px] text-muted-foreground">{label}</dt>
        <dd className="value">{value}{unit && <small>{unit}</small>}</dd>
        {foot && <dd className="text-xs text-muted-foreground tabular-nums">{foot}</dd>}
      </div>
      {children}
    </div>
  )
}

export function TrendMetric({ label, series, unit }: { label: string; series: MetricSeries; unit: string }) {
  const [active, setActive] = useState<number>()
  const points = toPoints(series)
  const first = points[0]
  const last = points.at(-1)
  const shown = (active === undefined ? undefined : points[active]) ?? last
  const values = points.map((p) => p[1])
  const range = first && last && points.length > 1 ? `近 ${duration(((last[0] - first[0]) * points.length) / (points.length - 1))} ${num(Math.min(...values), 1)}–${num(Math.max(...values), 1)}` : '还没有数据'
  return (
    <Metric label={label} value={num(shown?.[1], 1)} unit={series.unit ?? unit} foot={active === undefined || !shown ? range : clock(shown[0])}>
      {points.length > 1 && <Spark points={points} label={`${label}，${range}`} active={active} onActive={setActive} />}
    </Metric>
  )
}
