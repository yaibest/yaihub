import * as React from "react"
import { CircleCheckIcon, CirclePauseIcon, CircleXIcon, ClockIcon, EllipsisIcon, RefreshCwIcon, SearchIcon, TriangleAlertIcon } from "lucide-react"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { InputGroup, InputGroupAddon, InputGroupInput } from "@/components/ui/input-group"
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import type { Tone } from "@/data"
import { useQuery } from "@/lib/router"
import { cn } from "@/lib/utils"

const WIDTH = "mx-auto w-full max-w-[100rem] px-4 sm:px-6 lg:px-8"

/** 不滚动的区域也留出滚动条的位置，右边才能和滚动区域对齐。 */
const GUTTER = "roomy:overflow-y-hidden roomy:[scrollbar-gutter:stable]"

/** 页面标题。内容滚动时它不动。 */
export function PageHead({ title, description, children, tabs }: { title: string; description?: string; children?: React.ReactNode; tabs?: React.ReactNode }) {
  return (
    <header className={cn(GUTTER, "shrink-0")}><div className={cn(WIDTH, "pt-5 lg:pt-7", !tabs && "pb-5")}>
      <div className="flex flex-wrap items-end justify-between gap-x-8 gap-y-3">
        <div className="flex flex-col gap-1.5">
          <h1 className="font-heading text-2xl leading-tight font-semibold tracking-tight lg:text-[1.625rem]">{title}</h1>
          {description && <p className="text-sm text-muted-foreground">{description}</p>}
        </div>
        {children && <div className="flex items-center gap-3">{children}</div>}
      </div>
      {tabs && <div className="mt-3 mb-5">{tabs}</div>}
    </div></header>
  )
}

/** 内容在这里滚动：表单、卡片类页面用。 */
export function PageBody({ className, children }: { className?: string; children: React.ReactNode }) {
  return (
    <div data-scroll className="roomy:min-h-0 roomy:flex-1 roomy:overflow-y-auto roomy:[scrollbar-gutter:stable]">
      <div className={cn(WIDTH, "flex flex-col gap-5 pb-6", className)}>{children}</div>
    </div>
  )
}

/** 内容占满剩下的高度，自己不滚动：列表页用，由表格滚动。 */
export function PageFill({ children }: { children: React.ReactNode }) {
  return <div className={cn(GUTTER, "roomy:flex roomy:min-h-0 roomy:flex-1 roomy:flex-col")}><div className={cn(WIDTH, "flex flex-col gap-4 pb-6 roomy:min-h-0 roomy:flex-1")}>{children}</div></div>
}

const TONES = {
  good: [CircleCheckIcon, "text-success"],
  warn: [TriangleAlertIcon, "text-warning"],
  critical: [CircleXIcon, "text-critical"],
  busy: [RefreshCwIcon, "text-muted-foreground"],
  idle: [ClockIcon, "text-muted-foreground"],
  off: [CirclePauseIcon, "text-muted-foreground"],
} as const

export function ToneIcon({ tone, className }: { tone: Tone; className?: string }) {
  const [Icon, color] = TONES[tone]
  return <Icon className={cn("shrink-0", color, className)} aria-hidden />
}

/** 状态永远是“图标 + 文字”，不只靠颜色。 */
export function StatusBadge({ tone, children }: { tone: Tone; children: React.ReactNode }) {
  return <span className="inline-flex items-center gap-2 align-middle text-sm whitespace-nowrap"><ToneIcon tone={tone} className="size-4" />{children}</span>
}

export type Option = { value: string; label: string }
export function SimpleSelect({ value, onChange, options, className, size, ...props }: {
  value: string
  onChange: (value: string) => void
  options: Option[]
  className?: string
  size?: "sm" | "default"
  id?: string
  disabled?: boolean
  "aria-label"?: string
}) {
  const { id, disabled } = props
  return (
    <Select items={options} value={value} disabled={disabled} onValueChange={(next) => next !== null && onChange(next)}>
      <SelectTrigger id={id} size={size} aria-label={props["aria-label"]} className={cn("w-full", className)}><SelectValue /></SelectTrigger>
      <SelectContent alignItemWithTrigger={false}>
        <SelectGroup>
          {options.map((o) => <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>)}
        </SelectGroup>
      </SelectContent>
    </Select>
  )
}

/** 列表页的筛选条，和表格一起固定在上方。 */
export const Toolbar = ({ children }: { children: React.ReactNode }) => <div className="flex shrink-0 flex-wrap items-center gap-3">{children}</div>

/** 筛选条件写进地址；条件一变就回到第 1 页。 */
export function FilterSearch({ label }: { label: string }) {
  const { params, update } = useQuery()
  return (
    <InputGroup className="w-full sm:w-80">
      <InputGroupInput aria-label={label} placeholder={label} value={params.get("q") ?? ""} onChange={(e) => update({ q: e.target.value, page: undefined })} />
      <InputGroupAddon><SearchIcon /></InputGroupAddon>
    </InputGroup>
  )
}

export function FilterSelect({ name, all, options }: { name: string; all: string; options: Option[] }) {
  const { params, update } = useQuery()
  return <SimpleSelect aria-label={all} className="w-36" value={params.get(name) ?? ""} onChange={(v) => update({ [name]: v, page: undefined })} options={[{ value: "", label: all }, ...options]} />
}

export function RowMenu({ name, items, onDelete }: { name: string; items: [string, () => void][]; onDelete?: () => void }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button variant="ghost" size="icon-sm" aria-label={`${name} 的操作`} />}><EllipsisIcon /></DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-40">
        <DropdownMenuGroup>{items.map(([title, run]) => <DropdownMenuItem key={title} onClick={run}>{title}</DropdownMenuItem>)}</DropdownMenuGroup>
        <DropdownMenuSeparator />
        <DropdownMenuGroup><DropdownMenuItem variant="destructive" disabled={!onDelete} onClick={onDelete}>删除</DropdownMenuItem></DropdownMenuGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
