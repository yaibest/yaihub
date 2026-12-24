// SPDX-License-Identifier: Apache-2.0
import { useEffect, useRef, useState, type PointerEvent } from 'react'
import type { MetricSeries } from '../api/types.ts'
import { axis, clock, num, timeMarks } from '../lib/format.ts'
import { Btn, Empty, Panel } from './basic.tsx'

export type Point = readonly [time: number, value: number]

export const toPoints = (series: MetricSeries | undefined): Point[] =>
  (series?.points ?? []).flatMap((p) => (p[0] !== undefined && p[1] !== undefined && Number.isFinite(p[1]) ? [[p[0], p[1]] as const] : []))

const path = (points: readonly (readonly [number, number])[]) =>
  points.map(([x, y], i) => `${i ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)}`).join('')

/** 离 t 最近的点；点按时间升序。 */
export function nearest(points: readonly Point[], t: number): Point | undefined {
  let best: Point | undefined
  for (const point of points) if (!best || Math.abs(point[0] - t) <= Math.abs(best[0] - t)) best = point
  return best
}

const SPARK = { width: 120, height: 36 }

/** 数字旁边的小趋势线。鼠标在上面时，由外面显示那一刻的值。 */
export function Spark({ points, label, active, onActive }: { points: readonly Point[]; label: string; active?: number; onActive: (index?: number) => void }) {
  const { width, height } = SPARK
  const values = points.map((p) => p[1])
  const low = Math.min(...values)
  const span = Math.max(...values) - low || 1
  const x = (i: number) => 3 + (i / (points.length - 1)) * (width - 6)
  const y = (v: number) => height - 4 - ((v - low) / span) * (height - 8)
  const line = path(values.map((v, i) => [x(i), y(v)] as const))
  const at = active ?? points.length - 1
  const move = (e: PointerEvent<SVGSVGElement>) => {
    const box = e.currentTarget.getBoundingClientRect()
    onActive(Math.min(points.length - 1, Math.max(0, Math.round(((e.clientX - box.left) / box.width) * (points.length - 1)))))
  }
  return (
    <svg role="img" aria-label={label} viewBox={`0 0 ${width} ${height}`} className="h-9 max-w-30 min-w-0 flex-1" onPointerMove={move} onPointerLeave={() => onActive(undefined)}>
      <path d={`${line}L${x(points.length - 1)} ${height}L${x(0)} ${height}Z`} fill="var(--ink)" opacity=".06" />
      <path d={line} fill="none" stroke="var(--ink)" strokeWidth="1.5" strokeLinejoin="round" strokeLinecap="round" opacity=".55" />
      {active !== undefined && <path d={`M${x(at)} 0V${height}`} stroke="var(--ink)" opacity=".25" />}
      <circle cx={x(at)} cy={y(values[at] ?? low)} r="3" fill="var(--ink)" stroke="var(--panel)" strokeWidth="1.5" />
    </svg>
  )
}

export function niceMax(value: number): { max: number; step: number } {
  if (!(value > 0)) return { max: 1, step: 0.25 }
  const raw = value / 4
  const power = 10 ** Math.floor(Math.log10(raw))
  const step = [1, 2, 2.5, 5, 10].map((m) => m * power).find((s) => s >= raw) ?? raw
  return { max: step * Math.ceil(value / step - 1e-9), step }
}

export interface Line {
  name: string
  points: readonly Point[]
}

function useWidth(): [React.RefObject<HTMLDivElement | null>, number] {
  const ref = useRef<HTMLDivElement>(null)
  const [width, setWidth] = useState(800)
  useEffect(() => {
    if (!ref.current || typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(([entry]) => {
      if (entry && entry.contentRect.width > 0) setWidth(entry.contentRect.width)
    })
    observer.observe(ref.current)
    return () => observer.disconnect()
  }, [])
  return [ref, width]
}

/** 横轴默认是时间；给了 xName 时是普通数值，刻度就是数据里的那几个值。 */
export function LineChart({ title, lines, unit, xName }: { title: string; lines: readonly Line[]; unit: string; xName?: string }) {
  const label = (v: number) => (xName ? num(v, 2) : clock(v))
  const [box, width] = useWidth()
  const [table, setTable] = useState(false)
  const [hover, setHover] = useState<number>()
  const times = [...new Set(lines.flatMap((l) => l.points.map((p) => p[0])))].sort((a, b) => a - b)
  const start = times[0]
  const end = times.at(-1)
  const note = [unit, xName && `横轴：${xName}`].filter(Boolean).join('，')
  const toggle = times.length > 0 && <Btn small kind="ghost" onClick={() => setTable(!table)}>{table ? '以图表查看' : '以表格查看'}</Btn>
  if (start === undefined || end === undefined) return <Panel title={title} note={note}><Empty>还没有数据</Empty></Panel>

  const narrow = width < 560
  const height = 240
  const left = 52
  const right = narrow || lines.length > 5 ? 16 : 170
  const bottom = 28
  const { max, step } = niceMax(Math.max(...lines.flatMap((l) => l.points.map((p) => p[1]))))
  const x = (t: number) => left + ((t - start) / (end - start || 1)) * (width - left - right)
  const y = (v: number) => 12 + (1 - v / max) * (height - 12 - bottom)
  const ticks = Array.from({ length: Math.round(max / step) + 1 }, (_, i) => i * step)
  // 挨得太近的刻度不写，避免叠在一起
  const marks = xName
    ? times.reduce<{ at: number; text: string }[]>((out, t) => {
        const last = out.at(-1)
        return last && x(t) - x(last.at) < 44 ? out : [...out, { at: t, text: label(t) }]
      }, [])
    : timeMarks(start, end, narrow ? 3 : 6)
  const ends = lines
    .flatMap((line, i) => {
      const last = line.points.at(-1)
      return last ? [{ line, i, last, at: y(last[1]) }] : []
    })
    .sort((a, b) => a.at - b.at)
  ends.forEach((item, k) => {
    const above = ends[k - 1]
    if (above) item.at = Math.max(item.at, above.at + 17)
  })
  const at = hover === undefined ? undefined : nearest(times.map((t) => [t, 0] as const), hover)?.[0]
  const move = (e: PointerEvent<SVGSVGElement>) => {
    const rect = e.currentTarget.getBoundingClientRect()
    setHover(start + ((e.clientX - rect.left - left) / (width - left - right)) * (end - start))
  }
  return (
    <Panel title={title} note={note} actions={toggle}>
      {table ? (
        <div className="data-table max-h-80 overflow-y-auto">
          <table>
            <thead><tr><th>{xName ?? '时间'}</th>{lines.map((l) => <th key={l.name} className="num">{l.name}</th>)}</tr></thead>
            <tbody>
              {(xName ? times : times.toReversed()).map((t) => (
                <tr key={t}>
                  <td>{label(t)}</td>
                  {lines.map((l) => <td key={l.name} className="num">{num(l.points.find((p) => p[0] === t)?.[1], 2)}</td>)}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <>
          {(lines.length > 1 || narrow) && (
            <div className="legend">
              {lines.map((l, i) => <span key={l.name} className={`series-${i < 7 ? i + 1 : 'none'}`}><i />{l.name}</span>)}
            </div>
          )}
          <div className="chart" ref={box}>
            <svg height={height} role="img" aria-label={`${title}折线图`} onPointerMove={move} onPointerLeave={() => setHover(undefined)}>
              {ticks.map((v) => (
                <g key={v}>
                  <line x1={left} x2={width - right} y1={y(v)} y2={y(v)} stroke={v === 0 ? 'var(--line-strong)' : 'var(--line)'} />
                  <text x={left - 10} y={y(v) + 4} textAnchor="end">{axis(v)}</text>
                </g>
              ))}
              {marks.map(({ at: t, text }, i) => (
                <text key={i} x={x(t)} y={height - 6} textAnchor={i === 0 ? 'start' : t === end ? 'end' : 'middle'}>{text}</text>
              ))}
              {lines.map((l, i) => (
                <path key={l.name} className={`series-${i < 7 ? i + 1 : 'none'}`} d={path(l.points.map(([t, v]) => [x(t), y(v)]))} fill="none" stroke="var(--series)" strokeWidth="2" strokeLinejoin="round" />
              ))}
              {ends.map(({ line, i, last, at: labelY }) => (
                <g key={line.name} className={`series-${i < 7 ? i + 1 : 'none'}`}>
                  <circle cx={x(last[0])} cy={y(last[1])} r="3.5" fill="var(--series)" stroke="var(--panel)" strokeWidth="2" />
                  {right > 100 && <text className="end" x={x(last[0]) + 12} y={labelY + 4}>{line.name} {num(last[1], 1)}</text>}
                </g>
              ))}
              {at !== undefined && <line x1={x(at)} x2={x(at)} y1={12} y2={height - bottom} stroke="var(--line-strong)" />}
            </svg>
            {at !== undefined && (
              <div className="tip" style={x(at) > width / 2 ? { right: width - x(at) + 12 } : { left: x(at) + 12 }}>
                <div className="muted">{xName && `${xName} `}{label(at)}</div>
                {lines.map((l, i) => {
                  const point = nearest(l.points, at)
                  return point && (
                    <div key={l.name} className="row tight">
                      <i className={`swatch series-${i < 7 ? i + 1 : 'none'}`} />{l.name} <b>{num(point[1], 2)}</b> {unit}
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </>
      )}
    </Panel>
  )
}

const METRICS: Record<string, string> = {
  requests: '推理请求', requests_per_second: '推理请求', errors: '错误', ttft: '首 token 延迟', ttft_p50: '首 token 延迟 P50',
  ttft_p95: '首 token 延迟 P95', latency: '请求延迟', latency_p50: '请求延迟 P50', latency_p95: '请求延迟 P95', waiting: '排队请求',
  running: '运行中请求', inflight: '在途请求', kv_usage: 'KV 缓存使用率', preemptions: '抢占次数', generated_tokens: '生成 token',
  cpu_percent: 'CPU 使用率', memory_bytes: '内存占用', device_memory: '加速卡显存', device_utilization: '加速卡利用率',
  utilization: '加速卡利用率', temperature: '温度', power_watts: '功耗', disk_used: '磁盘占用', disk_used_percent: '磁盘使用率',
}
export const metricTitle = (name: string): string => METRICS[name] ?? name

/** 同名序列画在一张图里，用标签区分各条线。不认识的指标名原样显示。 */
export function MetricCharts({ series }: { series: readonly MetricSeries[] }) {
  const groups = Map.groupBy(series, (item) => item.name)
  if (series.length === 0) return <Panel><Empty>还没有指标。副本运行并收到请求后，这里会显示引擎和网关的指标。</Empty></Panel>
  return [...groups].map(([name, list]) => {
    const big = list.some((item) => item.unit === 'bytes')
    return (
      <LineChart
        key={name}
        title={metricTitle(name)}
        unit={big ? 'GiB' : (list[0]?.unit ?? '')}
        lines={list.map((item) => ({
          name: Object.values(item.labels ?? {}).join(' · ') || metricTitle(name),
          points: big ? toPoints(item).map(([t, v]) => [t, v / 2 ** 30] as const) : toPoints(item),
        }))}
      />
    )
  })
}
