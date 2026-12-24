import * as React from "react"

const W = 120
const H = 36

/** 数字旁边的小趋势线。鼠标移上去时，由外面显示那一刻的值。 */
export function Spark({ points, label, active, onActive }: { points: number[]; label: string; active?: number; onActive: (index?: number) => void }) {
  const low = Math.min(...points)
  const span = Math.max(...points) - low || 1
  const x = (i: number) => 3 + (i / (points.length - 1)) * (W - 6)
  const y = (v: number) => H - 4 - ((v - low) / span) * (H - 8)
  const line = points.map((v, i) => `${i ? "L" : "M"}${x(i).toFixed(1)} ${y(v).toFixed(1)}`).join("")
  const at = active ?? points.length - 1
  const onMove = (e: React.PointerEvent<SVGSVGElement>) => {
    const box = e.currentTarget.getBoundingClientRect()
    onActive(Math.min(points.length - 1, Math.max(0, Math.round(((e.clientX - box.x) / box.width) * (points.length - 1)))))
  }
  return (
    <svg role="img" aria-label={label} viewBox={`0 0 ${W} ${H}`} className="h-9 max-w-30 min-w-0 flex-1 text-foreground" onPointerMove={onMove} onPointerLeave={() => onActive(undefined)}>
      <path d={`${line}L${x(points.length - 1)} ${H}L${x(0)} ${H}Z`} fill="currentColor" opacity=".06" />
      <path d={line} fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinejoin="round" strokeLinecap="round" opacity=".55" />
      {active !== undefined && <path d={`M${x(at)} 0V${H}`} stroke="currentColor" opacity=".25" />}
      <circle cx={x(at)} cy={y(points[at] ?? low)} r="3" fill="currentColor" stroke="var(--card)" strokeWidth="1.5" />
    </svg>
  )
}
