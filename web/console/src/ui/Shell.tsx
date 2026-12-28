// SPDX-License-Identifier: Apache-2.0
// 外壳：侧栏（搜索、两级菜单、集群余量、账号）和内容区。只有内容区滚动。
import { BellIcon, ChevronRightIcon, ChevronsUpDownIcon, KeyRoundIcon, LogOutIcon, MonitorIcon, MoonIcon, SearchIcon, SunIcon, SunMoonIcon } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { Avatar, AvatarFallback } from '@/components/ui/avatar'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Command, CommandDialog, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator, DropdownMenuSub, DropdownMenuSubContent, DropdownMenuSubTrigger, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import {
  Sidebar, SidebarContent, SidebarFooter, SidebarGroup, SidebarHeader, SidebarInset, SidebarMenu, SidebarMenuButton, SidebarMenuItem, SidebarMenuSub, SidebarMenuSubButton, SidebarMenuSubItem, SidebarProvider, SidebarRail, SidebarTrigger, useSidebar,
} from '@/components/ui/sidebar'
import { TooltipProvider } from '@/components/ui/tooltip'
import { api } from '../api/client.ts'
import { useDeployments, useModels, useNodes, useServices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import { setToken } from '../api/session.ts'
import type { Overview } from '../api/types.ts'
import { ROLE_LABEL, useCan, useUser } from '../lib/permissions.ts'
import { go, href, useRoute } from '../lib/router.ts'
import { setTheme, useTheme, type Theme } from '../lib/theme.ts'
import { PasswordForm } from '../pages/Login.tsx'
import { AttentionList } from '../pages/Overview.tsx'
import { Btn, Empty, Load } from './basic.tsx'
import { Modal, ModalFoot } from './dialog.tsx'
import { ErrorBoundary } from './ErrorBoundary.tsx'
import { isOn, navFor, pageFor, type NavGroup } from './nav.ts'

const Logo = () => (
  <>
    <svg viewBox="0 0 24 24" fill="currentColor" className="size-6 shrink-0" aria-hidden>
      <rect x="2" y="2" width="13" height="13" rx="3.5" opacity=".38" />
      <rect x="9" y="9" width="13" height="13" rx="3.5" />
    </svg>
    <span className="font-heading text-lg font-semibold tracking-tight">yaihub</span>
  </>
)

type Open = 'search' | 'attention' | 'password'

export function Shell({ children }: { children: ReactNode }) {
  const { page, args } = useRoute()
  const user = useUser()
  const [open, setOpen] = useState<Open>()
  const platform = useCan('platform.read') // 使用者看不到集群，这里只剩菜单和账号
  const overview = useQuery(platform ? 'overview' : null, () => api('get', '/overview'))
  const attention = overview.data?.attention.length ?? 0
  const close = () => setOpen(undefined)
  const main = useRef<HTMLElement>(null)

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault()
        if (!document.querySelector('[role=dialog],[role=alertdialog]')) setOpen('search')
      }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [])
  // 换了页面就从头看起；换标签页、翻页时不动
  const place = [page, ...(page === 'settings' || page === 'users' ? args : args.slice(0, 1))].join('/')
  useLayoutEffect(() => {
    if (main.current) main.current.scrollTop = 0
  }, [place])

  return (
    <TooltipProvider>
      <SidebarProvider>
        <Sidebar collapsible="icon">
          <SidebarHeader className="gap-2 pt-4">
            <div className="flex h-10 items-center justify-between pl-3 group-data-[collapsible=icon]:justify-center group-data-[collapsible=icon]:pl-0">
              <a href={href(pageFor(user, 'overview'))} aria-label="yaihub，回到首页" className="flex items-center gap-2.5 rounded-md text-sidebar-primary outline-none group-data-[collapsible=icon]:hidden focus-visible:ring-2 focus-visible:ring-sidebar-ring"><Logo /></a>
              <SidebarTrigger className="text-sidebar-foreground hover:bg-sidebar-accent! hover:text-sidebar-accent-foreground max-md:hidden" />
            </div>
            <SidebarMenu>
              <SidebarMenuItem>
                <SidebarMenuButton tooltip="搜索" className="bg-sidebar-accent/60" onClick={() => setOpen('search')}>
                  <SearchIcon /><span>搜索</span><kbd className="ml-auto font-sans text-xs group-data-[collapsible=icon]:hidden">⌘K</kbd>
                </SidebarMenuButton>
              </SidebarMenuItem>
            </SidebarMenu>
          </SidebarHeader>
          <SidebarContent><MainNav page={page} /></SidebarContent>
          <SidebarFooter className="gap-3 pb-4">
            {overview.data && <ClusterMeter data={overview.data} />}
            <SidebarMenu>
              {platform && <SidebarMenuItem>
                <SidebarMenuButton tooltip={`需要处理：${attention} 件`} aria-label={`需要处理：${attention} 件`} onClick={() => setOpen('attention')}>
                  <BellIcon /><span>需要处理</span><span className="ml-auto text-sidebar-primary tabular-nums group-data-[collapsible=icon]:hidden">{attention}</span>
                </SidebarMenuButton>
              </SidebarMenuItem>}
              <Account onPassword={() => setOpen('password')} />
            </SidebarMenu>
          </SidebarFooter>
          <SidebarRail />
        </Sidebar>
        <SidebarInset>
          <div className="flex h-14 shrink-0 items-center gap-3 border-b bg-card px-4 md:hidden"><SidebarTrigger /><Logo /></div>
          <main ref={main} data-scroll className="page min-h-0 flex-1 overflow-y-auto roomy:[scrollbar-gutter:stable]">
            <div className="mx-auto flex min-h-full w-full max-w-[100rem] flex-col gap-4 px-4 pb-6 sm:px-6 lg:px-8 roomy:has-data-fill:h-full">
              <ErrorBoundary key={page}>{children}</ErrorBoundary>
            </div>
          </main>
        </SidebarInset>
        {open === 'search' && <SearchDialog onClose={close} />}
        {open === 'attention' && (
          <Modal title="需要处理" onClose={close}>
            <div className="-mx-6 sm:-mx-8" onClick={(e) => (e.target as Element).closest('a') && close()}>
              <Load query={overview}>
                {(data) => (data.attention.length ? <AttentionList items={data.attention} /> : <Empty>没有需要处理的事项</Empty>)}
              </Load>
            </div>
            <ModalFoot><Btn onClick={close}>关闭</Btn></ModalFoot>
          </Modal>
        )}
        {open === 'password' && <Modal title="修改密码" size="sm" onClose={close}><PasswordForm onDone={close} onCancel={close} /></Modal>}
      </SidebarProvider>
    </TooltipProvider>
  )
}

/** 在任何页面都能看到集群还剩多少卡。 */
function ClusterMeter({ data }: { data: Overview }) {
  const nodes = Object.values(data.nodes).reduce((a, b) => a + b, 0)
  return (
    <a href={href('nodes')} className="mx-1 flex flex-col gap-2.5 rounded-lg px-2 py-2 text-[13px] outline-none group-data-[collapsible=icon]:hidden hover:text-sidebar-accent-foreground focus-visible:ring-2 focus-visible:ring-sidebar-ring">
      <span className="flex justify-between tabular-nums"><span>加速卡</span><span><b className="font-medium text-sidebar-primary">{data.devicesUsed}</b> / {data.devices}</span></span>
      <span aria-hidden className="flex h-1 overflow-hidden rounded-full bg-sidebar-accent"><i className="bg-sidebar-primary" style={{ width: `${data.devices ? (data.devicesUsed / data.devices) * 100 : 0}%` }} /></span>
      <span className="flex justify-between tabular-nums"><span>在线节点</span><span><b className="font-medium text-sidebar-primary">{data.nodes.online ?? 0}</b> / {nodes}</span></span>
    </a>
  )
}

function MainNav({ page: asked }: { page: string }) {
  const user = useUser()
  const page = pageFor(user, asked)
  const { state, isMobile, setOpenMobile } = useSidebar()
  const nav = navFor(user)
  const current = nav.find((g) => g.items?.some((i) => isOn(i, page)))?.text
  // 换到另一组的页面时，只展开这一组，免得越开越长；同一组里由用户自己开关
  const [open, setOpen] = useState<Record<string, boolean>>({})
  const [seen, setSeen] = useState<string>()
  if (seen !== current) {
    setSeen(current)
    setOpen(current ? { [current]: true } : {})
  }
  const flyout = state === 'collapsed' && !isMobile
  const done = () => setOpenMobile(false)
  return (
    <SidebarGroup>
      <nav aria-label="主导航">
        <SidebarMenu>
          {nav.map((group) =>
            !group.items ? (
              <SidebarMenuItem key={group.text}>
                <SidebarMenuButton isActive={group.page === page} aria-current={group.page === page ? 'page' : undefined} tooltip={group.text} render={<a href={href(group.page ?? '')} onClick={done} />}>
                  <group.icon /><span>{group.text}</span>
                </SidebarMenuButton>
              </SidebarMenuItem>
            ) : flyout ? (
              <Flyout key={group.text} group={group} page={page} active={group.text === current} />
            ) : (
              <Collapsible key={group.text} render={<SidebarMenuItem />} className="group/collapsible" open={open[group.text] ?? false} onOpenChange={(on) => setOpen({ ...open, [group.text]: on })}>
                <CollapsibleTrigger render={<SidebarMenuButton />}>
                  <group.icon /><span>{group.text}</span>
                  <ChevronRightIcon className="ml-auto transition-transform duration-200 group-data-open/collapsible:rotate-90" />
                </CollapsibleTrigger>
                <CollapsibleContent className="h-(--collapsible-panel-height) overflow-hidden transition-[height] duration-200 data-ending-style:h-0 data-starting-style:h-0">
                  <SidebarMenuSub>
                    {group.items.map((item) => (
                      <SidebarMenuSubItem key={item.page}>
                        <SidebarMenuSubButton isActive={isOn(item, page)} aria-current={isOn(item, page) ? 'page' : undefined} render={<a href={href(item.page)} onClick={done} />}><span>{item.text}</span></SidebarMenuSubButton>
                      </SidebarMenuSubItem>
                    ))}
                  </SidebarMenuSub>
                </CollapsibleContent>
              </Collapsible>
            )
          )}
        </SidebarMenu>
      </nav>
    </SidebarGroup>
  )
}

/** 侧栏收成图标时，二级菜单从旁边弹出。 */
function Flyout({ group, page, active }: { group: NavGroup; page: string; active: boolean }) {
  return (
    <SidebarMenuItem>
      <DropdownMenu>
        <DropdownMenuTrigger render={<SidebarMenuButton isActive={active} aria-label={group.text} />}><group.icon /></DropdownMenuTrigger>
        <DropdownMenuContent side="right" align="start" sideOffset={8} className="w-40">
          <DropdownMenuGroup>
            <DropdownMenuLabel>{group.text}</DropdownMenuLabel>
            {group.items?.map((item) => <DropdownMenuItem key={item.page} className={isOn(item, page) ? 'font-medium' : undefined} render={<a href={href(item.page)} />}>{item.text}</DropdownMenuItem>)}
          </DropdownMenuGroup>
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuItem>
  )
}

function Account({ onPassword }: { onPassword: () => void }) {
  const user = useUser()
  const theme = useTheme()
  const { isMobile } = useSidebar()
  const logout = async () => {
    // 令牌已经失效也要能退出
    await api('post', '/logout').catch(() => undefined)
    setToken(null)
  }
  return (
    <SidebarMenuItem>
      <DropdownMenu>
        <DropdownMenuTrigger render={<SidebarMenuButton aria-label={`${user.name} 的账号菜单`} className="group-data-[collapsible=icon]:p-1.5!" />}>
          <Avatar className="-ml-1 size-7 group-data-[collapsible=icon]:ml-0"><AvatarFallback className="bg-sidebar-primary text-xs font-semibold text-sidebar-primary-foreground">{user.name[0]?.toUpperCase()}</AvatarFallback></Avatar>
          <span>{user.name}</span><ChevronsUpDownIcon className="ml-auto group-data-[collapsible=icon]:hidden" />
        </DropdownMenuTrigger>
        <DropdownMenuContent side={isMobile ? 'top' : 'right'} align="end" sideOffset={8} className="w-52">
          <DropdownMenuGroup><DropdownMenuLabel>{user.name} · {ROLE_LABEL[user.role]}</DropdownMenuLabel></DropdownMenuGroup>
          <DropdownMenuSeparator />
          <DropdownMenuGroup>
            <DropdownMenuSub>
              <DropdownMenuSubTrigger><SunMoonIcon />外观</DropdownMenuSubTrigger>
              <DropdownMenuSubContent>
                <DropdownMenuRadioGroup value={theme} onValueChange={(v) => setTheme(v as Theme)}>
                  <DropdownMenuRadioItem value="auto"><MonitorIcon />跟随系统</DropdownMenuRadioItem>
                  <DropdownMenuRadioItem value="light"><SunIcon />浅色</DropdownMenuRadioItem>
                  <DropdownMenuRadioItem value="dark"><MoonIcon />深色</DropdownMenuRadioItem>
                </DropdownMenuRadioGroup>
              </DropdownMenuSubContent>
            </DropdownMenuSub>
            {(user.source ?? 'local') === 'local' && <DropdownMenuItem onClick={onPassword}><KeyRoundIcon />修改密码</DropdownMenuItem>}
          </DropdownMenuGroup>
          <DropdownMenuSeparator />
          <DropdownMenuGroup><DropdownMenuItem onClick={() => void logout()}><LogOutIcon />退出登录</DropdownMenuItem></DropdownMenuGroup>
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuItem>
  )
}

function SearchDialog({ onClose }: { onClose: () => void }) {
  const user = useUser()
  const what = useCan('platform.read') ? '搜索页面、部署、服务、节点、模型' : '搜索页面、服务'
  const groups = [
    ['页面', navFor(user).flatMap((g) => g.items ?? [{ page: g.page ?? '', text: g.text }]).map((i) => [i.text, href(i.page)] as const)],
    ['部署', (useDeployments().data ?? []).map((d) => [d.name, href('deployments', d.name)] as const)],
    ['服务', (useServices().data ?? []).map((s) => [s.name, `${href('services')}?q=${encodeURIComponent(s.name)}`] as const)],
    ['节点', (useNodes().data ?? []).map((n) => [n.name, href('nodes', n.name)] as const)],
    ['模型', (useModels().data ?? []).map((m) => [m.name, href('models', m.id)] as const)],
  ] as const
  const open = (to: string) => {
    onClose()
    go(to)
  }
  return (
    <CommandDialog open onOpenChange={(on) => !on && onClose()} title="搜索" description={what}>
      <Command>
        <CommandInput placeholder={what} />
        <CommandList>
          <CommandEmpty>没有找到</CommandEmpty>
          {groups.map(([kind, items]) => items.length > 0 && (
            <CommandGroup key={kind} heading={kind}>
              {items.map(([name, to]) => <CommandItem key={to} value={`${kind} ${name} ${to}`} onSelect={() => open(to)}>{name}</CommandItem>)}
            </CommandGroup>
          ))}
        </CommandList>
      </Command>
    </CommandDialog>
  )
}
