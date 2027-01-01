// SPDX-License-Identifier: Apache-2.0
import { Copy, EllipsisIcon, LoaderCircle, type LucideIcon } from 'lucide-react'
import { useState, type ButtonHTMLAttributes, type ReactNode } from 'react'
import { Badge } from '@/components/ui/badge'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { cn } from 'cn'
import { ApiError } from '../api/client.ts'
import { refreshAll, type Query } from '../api/query.ts'
import { ago, dateTime } from '../lib/format.ts'
import { useNow } from '../lib/clock.ts'
import { can, needText, useUser, type Permission } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { toast } from './dialog.tsx'
import { NOTE, StatusIcon, WARN, type StatusInfo } from './status.tsx'

export const Spinner = () => <LoaderCircle size={16} className="spin" aria-hidden />

type Kind = 'primary' | 'ghost' | 'danger' | 'ghost danger'
const look = (kind: Kind | undefined, small: boolean | undefined) =>
  ({ variant: kind === 'primary' ? 'default' : kind === 'danger' ? 'destructive' : kind ? 'ghost' : 'outline', size: small ? 'sm' : 'default' }) as const
const tint = (kind: Kind | undefined) => (kind === 'ghost danger' ? 'text-destructive hover:text-destructive' : undefined)

type BtnProps = Omit<ButtonHTMLAttributes<HTMLButtonElement>, 'onClick'> & {
  kind?: Kind
  small?: boolean
  icon?: LucideIcon
  /** 没有这个权限时按钮不可点，并说明需要什么角色。 */
  need?: Permission
  /** 要动的对象在哪个项目里；项目管理员只能动自己项目的。 */
  project?: string
  /** 返回 Promise 时，完成之前按钮不可重复点击。 */
  onClick?: () => unknown
}
export function Btn({ kind, small, icon: Icon, need, project, onClick, disabled, title, children, className, type = 'button', ...rest }: BtnProps) {
  const user = useUser()
  const [busy, setBusy] = useState(false)
  const denied = need !== undefined && !can(user, need, project)
  const click = async () => {
    if (!onClick) return
    setBusy(true)
    try {
      await onClick()
    } finally {
      setBusy(false)
    }
  }
  return (
    <Button
      {...rest}
      {...look(kind, small)}
      type={type}
      // 不可点时仍要能看到 title 里的原因
      className={cn(tint(kind), 'disabled:pointer-events-auto disabled:cursor-not-allowed', className)}
      disabled={disabled || busy || denied}
      title={denied && need ? needText(need) : title}
      onClick={onClick ? () => void click() : undefined}
    >
      {busy ? <Spinner /> : Icon && <Icon data-icon="inline-start" aria-hidden />}
      {children}
    </Button>
  )
}

export function LinkBtn({ to, kind, small, icon: Icon, need, project, children }: {
  to: string
  kind?: 'primary' | 'ghost'
  small?: boolean
  icon?: LucideIcon
  need?: Permission
  project?: string
  children: ReactNode
}) {
  const user = useUser()
  if (need && !can(user, need, project)) return <Btn kind={kind} small={small} icon={Icon} need={need} project={project}>{children}</Btn>
  return (
    <a className={cn(buttonVariants(look(kind, small)))} href={to}>
      {Icon && <Icon data-icon="inline-start" aria-hidden />}
      {children}
    </a>
  )
}

/** 页面标题。内容滚动时，标题、按钮和标签页停在上方。 */
export function PageHead({ title, sub, crumb, facts, tabs, children }: {
  title: ReactNode
  sub?: ReactNode
  crumb?: { to: string; text: string }
  facts?: readonly (readonly [string, ReactNode])[]
  tabs?: ReactNode
  children?: ReactNode
}) {
  return (
    <>
      <header className="sticky top-0 z-30 -mx-1 shrink-0 bg-background px-1 pt-5 pb-1 lg:pt-7">
        <div className="flex flex-wrap items-end justify-between gap-x-8 gap-y-3 lg:flex-nowrap">
          <div className="flex min-w-0 flex-col gap-1.5">
            {crumb && <div className="text-[13px] text-muted-foreground"><a href={crumb.to} className="hover:text-foreground">{crumb.text}</a> /</div>}
            <h1 className="flex flex-wrap items-center gap-x-3.5 gap-y-1 font-heading text-2xl leading-tight font-semibold tracking-tight wrap-anywhere lg:text-[1.625rem] [&_.status]:font-sans [&_.status]:text-sm [&_.status]:font-medium [&_.status]:tracking-normal">{title}</h1>
            {sub && <p className="max-w-4xl text-muted-foreground">{sub}</p>}
          </div>
          {children && <div className="flex shrink-0 flex-wrap items-center gap-2.5">{children}</div>}
        </div>
        {tabs && <div className="mt-3">{tabs}</div>}
      </header>
      {facts && (
        <Card className="shrink-0 py-4"><CardContent>
          <dl className="facts">
            {facts.map(([name, value]) => <div key={name}><dt>{name}</dt><dd>{value}</dd></div>)}
          </dl>
        </CardContent></Card>
      )}
    </>
  )
}

export function Panel({ title, note, more, actions, flush, children }: {
  title?: ReactNode
  note?: ReactNode
  more?: ReactNode
  actions?: ReactNode
  /** 内容贴着面板边缘，用于表格和带分隔线的列表。 */
  flush?: boolean
  children: ReactNode
}) {
  return (
    <Card render="section" className={cn('shrink-0 gap-0 py-0', !title && !flush && 'pt-5')}>
      {title && (
        <div className={cn('flex min-h-12 flex-wrap items-center gap-x-3 gap-y-1.5 px-5 py-2', flush && 'border-b')}>
          <h2 className="font-heading text-[15px] font-semibold">{title}</h2>
          {note && <span className="text-[13px] text-muted-foreground">{note}</span>}
          {more && <span className="ml-auto text-[13px] text-muted-foreground">{more}</span>}
          {actions && <><span className="space" />{actions}</>}
        </div>
      )}
      {/* 面板里的表格贴边，其他内容留边距 */}
      <CardContent className={flush ? 'px-0' : 'pb-5 [&>.data-table]:-mx-5 [&>.data-table]:w-auto [&>.table:last-child]:-mb-3 [&>:first-child]:mt-0'}>{children}</CardContent>
    </Card>
  )
}

/** 读取失败、正在读取、读取成功三种情况的统一处理。 */
export function Load<T>({ query, children }: { query: Query<T>; children: (data: T) => ReactNode }) {
  const { data, error } = query
  if (data === undefined) {
    if (!error) return <div className="empty grid place-items-center"><Spinner /><span className="sr-only">正在加载</span></div>
    const forbidden = error instanceof ApiError && error.status === 403
    const switching = error instanceof ApiError && error.status === 503
    return (
      <Callout tone="warn" title={forbidden ? '没有权限查看' : switching ? '控制面正在切换，会自动重试' : '读取失败'}>
        <p>{error.message}</p>
        {!forbidden && <div className="row mt"><Btn small onClick={refreshAll}>重新加载</Btn></div>}
      </Callout>
    )
  }
  return (
    <>
      {error && <Callout tone="warn" title="数据可能不是最新的"><p>{error.message}</p></Callout>}
      {children(data)}
    </>
  )
}

export function Callout({ tone = 'info', title, status, children }: {
  tone?: 'info' | 'warn' | 'critical'
  title: ReactNode
  status?: StatusInfo
  children?: ReactNode
}) {
  return (
    <section className={cn('callout shrink-0', tone)}>
      <h3><StatusIcon info={status ?? (tone === 'info' ? NOTE : WARN)} size={18} />{title}</h3>
      {children}
    </section>
  )
}

export const Note = ({ status = NOTE, children }: { status?: StatusInfo; children: ReactNode }) => (
  <div className="note"><StatusIcon info={status} /><span>{children}</span></div>
)

export async function copy(text: string): Promise<void> {
  try {
    if (!navigator.clipboard) throw new Error('insecure')
    await navigator.clipboard.writeText(text)
    toast('已复制')
  } catch {
    toast('浏览器不允许自动复制，请手动选中复制')
  }
}

export function Code({ text, fixed }: { text: string; fixed?: boolean }) {
  return (
    <div className="code">
      <pre className={fixed ? 'capped' : undefined}>{text}</pre>
      <Btn small icon={Copy} onClick={() => copy(text)}>复制</Btn>
    </div>
  )
}

export function Meter({ value, width, label }: { value: number; width?: number; label?: string }) {
  const percent = Math.round(Math.min(1, Math.max(0, value)) * 100)
  return (
    <div className="meter" style={{ width }} role="meter" aria-label={label ?? '占用'} aria-valuenow={percent} aria-valuemin={0} aria-valuemax={100}>
      <i style={{ width: `${percent}%` }} />
    </div>
  )
}

export function Ago({ at }: { at: string | null | undefined }) {
  const now = useNow()
  return <span title={dateTime(at)}>{ago(at, now)}</span>
}

/** 部署标识色：前 7 个部署有颜色，之后一律灰色，不生成新颜色。 */
export const seriesClass = (color: number | undefined): string =>
  color !== undefined && color >= 1 && color <= 7 ? `series-${color}` : 'series-none'

export function DeploymentName({ name, color, link = true }: { name: string; color?: number; link?: boolean }) {
  return (
    <span className="row tight">
      <i className={`swatch ${seriesClass(color)}`} aria-hidden />
      {link ? <a className="entity" href={href('deployments', name)}>{name}</a> : <span className="entity">{name}</span>}
    </span>
  )
}

export function Segmented<T extends string>({ label, value, options, onChange, disabled }: {
  label: string
  value: T
  options: readonly (readonly [T, string])[]
  onChange: (value: T) => void
  disabled?: boolean
}) {
  return (
    <div className="segmented" role="group" aria-label={label}>
      {options.map(([key, text]) => (
        <button key={key} type="button" disabled={disabled} aria-pressed={key === value} onClick={() => onChange(key)}>{text}</button>
      ))}
    </div>
  )
}

/** 页内标签。每个标签都是链接，可以收藏、可以后退。 */
export function Tabs({ items, current }: { items: readonly (readonly [string, string, string])[]; current: string }) {
  return (
    <nav className="flex shrink-0 gap-7 overflow-x-auto overflow-y-hidden border-b">
      {items.map(([key, text, to]) => (
        <a key={key} href={to} aria-current={key === current ? 'page' : undefined}
          className="relative flex h-10 shrink-0 items-center rounded-sm font-medium text-muted-foreground outline-none after:absolute after:inset-x-0 after:bottom-0 after:h-0.5 hover:text-foreground focus-visible:ring-3 focus-visible:ring-ring/50 aria-[current=page]:text-foreground aria-[current=page]:after:bg-foreground">{text}</a>
      ))}
    </nav>
  )
}

export const Empty = ({ children }: { children: ReactNode }) => <div className="empty">{children}</div>
export const Tag = ({ children }: { children: ReactNode }) => <Badge variant="secondary">{children}</Badge>

/** 带文字的操作菜单，里面放 MenuItem。 */
export function Menu({ label, children }: { label: string; children: ReactNode }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button variant="outline" />}>{label}</DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-44"><DropdownMenuGroup>{children}</DropdownMenuGroup></DropdownMenuContent>
    </DropdownMenu>
  )
}

/** 表格每行右端的“⋯”菜单。点菜单不算点这一行，否则能点的行会跳到详情，确认框也跟着没了。 */
export function RowMenu({ name, children }: { name: string; children: ReactNode }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button variant="ghost" size="icon-sm" aria-label={`${name} 的操作`} />}><EllipsisIcon /></DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-40" onClick={(e) => e.stopPropagation()}><DropdownMenuGroup>{children}</DropdownMenuGroup></DropdownMenuContent>
    </DropdownMenu>
  )
}

export function MenuItem({ need, project, danger, disabled, title, to, onClick, children }: {
  need?: Permission
  project?: string
  danger?: boolean
  disabled?: boolean
  title?: string
  to?: string
  onClick?: () => unknown
  children: ReactNode
}) {
  const user = useUser()
  const denied = need !== undefined && !can(user, need, project)
  return (
    <DropdownMenuItem
      variant={danger ? 'destructive' : 'default'}
      className="data-disabled:pointer-events-auto data-disabled:cursor-not-allowed"
      disabled={disabled || denied}
      title={denied && need ? needText(need) : title}
      render={to ? <a href={to} /> : undefined}
      onClick={onClick ? () => void onClick() : undefined}
    >{children}</DropdownMenuItem>
  )
}
