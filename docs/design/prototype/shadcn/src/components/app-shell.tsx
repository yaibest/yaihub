import * as React from "react"
import { BellIcon, ChevronRightIcon, ChevronsUpDownIcon, KeyRoundIcon, LogOutIcon, MonitorIcon, MoonIcon, SearchIcon, SunIcon, SunMoonIcon } from "lucide-react"
import { toast } from "sonner"
import { useTheme } from "@/components/theme-provider"
import { Avatar, AvatarFallback } from "@/components/ui/avatar"
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible"
import { Command, CommandDialog, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from "@/components/ui/command"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator, DropdownMenuSub, DropdownMenuSubContent, DropdownMenuSubTrigger, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import {
  Sidebar, SidebarContent, SidebarFooter, SidebarGroup, SidebarHeader, SidebarInset, SidebarMenu, SidebarMenuButton, SidebarMenuItem, SidebarMenuSub, SidebarMenuSubButton, SidebarMenuSubItem, SidebarProvider, SidebarRail, SidebarTrigger, useSidebar,
} from "@/components/ui/sidebar"
import { CLUSTER, deployments, ISSUES } from "@/data"
import { href, locate, NAV, type NavGroup } from "@/nav"

export function AppShell({ page, children }: { page: string; children: React.ReactNode }) {
  const { group } = locate(page)
  return (
    <SidebarProvider>
      <Sidebar collapsible="icon">
        <SidebarHeader className="gap-2 pt-4">
          <div className="flex h-10 items-center justify-between pl-3 group-data-[collapsible=icon]:justify-center group-data-[collapsible=icon]:pl-0">
            <a href={href("overview")} className="flex items-center gap-2.5 rounded-md text-sidebar-primary outline-none group-data-[collapsible=icon]:hidden focus-visible:ring-2 focus-visible:ring-sidebar-ring">
              <Logo /><span className="font-heading text-lg font-semibold tracking-tight">yaihub</span>
            </a>
            <SidebarTrigger className="text-sidebar-foreground hover:bg-sidebar-accent! hover:text-sidebar-accent-foreground max-md:hidden" />
          </div>
          <SidebarMenu><SearchItem /></SidebarMenu>
        </SidebarHeader>
        <SidebarContent><MainNav page={page} current={group?.title} /></SidebarContent>
        <SidebarFooter className="gap-3 pb-4">
          <ClusterMeter />
          <SidebarMenu><NoticeItem /><UserItem /></SidebarMenu>
        </SidebarFooter>
        <SidebarRail />
      </Sidebar>
      <SidebarInset>
        <div className="flex h-14 shrink-0 items-center gap-3 border-b bg-card px-4 md:hidden">
          <SidebarTrigger /><Logo /><span className="font-heading text-lg font-semibold tracking-tight">yaihub</span>
        </div>
        <div data-scroll className="min-h-0 flex-1 overflow-y-auto roomy:flex roomy:flex-col roomy:overflow-hidden">{children}</div>
      </SidebarInset>
    </SidebarProvider>
  )
}

const Logo = () => (
  <svg viewBox="0 0 24 24" fill="currentColor" className="size-6 shrink-0" aria-hidden>
    <rect x="2" y="2" width="13" height="13" rx="3.5" opacity=".38" />
    <rect x="9" y="9" width="13" height="13" rx="3.5" />
  </svg>
)

/** 在任何页面都能看到集群还剩多少卡。 */
function ClusterMeter() {
  const { used, total, online, nodes } = CLUSTER
  return (
    <a href={href("nodes")} className="mx-1 flex flex-col gap-2.5 rounded-lg px-2 py-2 text-[13px] outline-none group-data-[collapsible=icon]:hidden hover:text-sidebar-accent-foreground focus-visible:ring-2 focus-visible:ring-sidebar-ring">
      <span className="flex justify-between tabular-nums"><span>加速卡</span><span><b className="font-medium text-sidebar-primary">{used}</b> / {total}</span></span>
      <span aria-hidden className="flex h-1 overflow-hidden rounded-full bg-sidebar-accent"><i className="bg-sidebar-primary" style={{ width: `${(used / total) * 100}%` }} /></span>
      <span className="flex justify-between tabular-nums"><span>在线节点</span><span><b className="font-medium text-sidebar-primary">{online}</b> / {nodes}</span></span>
    </a>
  )
}

function MainNav({ page, current }: { page: string; current?: string }) {
  const { state, isMobile, setOpenMobile } = useSidebar()
  // 当前页所在的组自动展开；其他组由用户自己开关
  const [open, setOpen] = React.useState<Record<string, boolean>>({})
  const [seen, setSeen] = React.useState<string>()
  if (current && seen !== page) {
    setSeen(page)
    setOpen({ ...open, [current]: true })
  }
  const flyout = state === "collapsed" && !isMobile
  const done = () => setOpenMobile(false)
  return (
    <SidebarGroup>
      <SidebarMenu>
        {NAV.map((group) =>
          !group.items ? (
            <SidebarMenuItem key={group.title}>
              <SidebarMenuButton isActive={group.page === page} tooltip={group.title} render={<a href={href(group.page ?? "")} onClick={done} />}>
                <group.icon /><span>{group.title}</span>
              </SidebarMenuButton>
            </SidebarMenuItem>
          ) : flyout ? (
            <FlyoutGroup key={group.title} group={group} page={page} active={group.title === current} />
          ) : (
            <Collapsible key={group.title} render={<SidebarMenuItem />} className="group/collapsible" open={open[group.title] ?? false} onOpenChange={(on) => setOpen({ ...open, [group.title]: on })}>
              <CollapsibleTrigger render={<SidebarMenuButton />}>
                <group.icon /><span>{group.title}</span>
                <ChevronRightIcon className="ml-auto transition-transform duration-200 group-data-open/collapsible:rotate-90" />
              </CollapsibleTrigger>
              <CollapsibleContent className="h-(--collapsible-panel-height) overflow-hidden transition-[height] duration-200 data-ending-style:h-0 data-starting-style:h-0">
                <SidebarMenuSub>
                  {group.items.map((item) => (
                    <SidebarMenuSubItem key={item.page}>
                      <SidebarMenuSubButton isActive={item.page === page} aria-current={item.page === page ? "page" : undefined} render={<a href={href(item.page)} onClick={done} />}>
                        <span>{item.title}</span>
                      </SidebarMenuSubButton>
                    </SidebarMenuSubItem>
                  ))}
                </SidebarMenuSub>
              </CollapsibleContent>
            </Collapsible>
          )
        )}
      </SidebarMenu>
    </SidebarGroup>
  )
}

/** 侧栏收成图标时，二级菜单从旁边弹出。 */
function FlyoutGroup({ group, page, active }: { group: NavGroup; page: string; active: boolean }) {
  return (
    <SidebarMenuItem>
      <DropdownMenu>
        <DropdownMenuTrigger render={<SidebarMenuButton isActive={active} aria-label={group.title} />}><group.icon /></DropdownMenuTrigger>
        <DropdownMenuContent side="right" align="start" sideOffset={8} className="w-40">
          <DropdownMenuGroup>
            <DropdownMenuLabel>{group.title}</DropdownMenuLabel>
            {group.items?.map((item) => (
              <DropdownMenuItem key={item.page} className={item.page === page ? "font-medium" : undefined} render={<a href={href(item.page)} />}>{item.title}</DropdownMenuItem>
            ))}
          </DropdownMenuGroup>
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuItem>
  )
}

function SearchItem() {
  const [open, setOpen] = React.useState(false)
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault()
        setOpen((on) => !on)
      }
    }
    document.addEventListener("keydown", onKey)
    return () => document.removeEventListener("keydown", onKey)
  }, [])
  const go = (to: string) => {
    setOpen(false)
    location.assign(to)
  }
  return (
    <>
      <SidebarMenuItem>
        <SidebarMenuButton tooltip="搜索" className="bg-sidebar-accent/60" onClick={() => setOpen(true)}>
          <SearchIcon /><span>搜索</span><kbd className="ml-auto font-sans text-xs group-data-[collapsible=icon]:hidden">⌘K</kbd>
        </SidebarMenuButton>
      </SidebarMenuItem>
      <CommandDialog open={open} onOpenChange={setOpen} title="搜索" description="搜索页面和部署">
        <Command>
          <CommandInput placeholder="搜索页面、部署" />
          <CommandList>
            <CommandEmpty>没有找到</CommandEmpty>
            <CommandGroup heading="页面">
              {NAV.flatMap((g) => g.items ?? [{ page: g.page ?? "", title: g.title }]).map((i) => <CommandItem key={i.page} value={`${i.title} ${i.page}`} onSelect={() => go(href(i.page))}>{i.title}</CommandItem>)}
            </CommandGroup>
            <CommandGroup heading="部署">
              {deployments.map((d) => <CommandItem key={d.name} value={d.name} onSelect={() => go(href("deployments"))}>{d.name}</CommandItem>)}
            </CommandGroup>
          </CommandList>
        </Command>
      </CommandDialog>
    </>
  )
}

function NoticeItem() {
  return (
    <SidebarMenuItem>
      <SidebarMenuButton tooltip={`需要处理：${ISSUES.length} 件`} render={<a href={href("overview")} />}>
        <BellIcon /><span>需要处理</span><span className="ml-auto text-sidebar-primary tabular-nums group-data-[collapsible=icon]:hidden">{ISSUES.length}</span>
      </SidebarMenuButton>
    </SidebarMenuItem>
  )
}

function UserItem() {
  const { isMobile } = useSidebar()
  const { theme, setTheme } = useTheme()
  return (
    <SidebarMenuItem>
    <DropdownMenu>
      <DropdownMenuTrigger render={<SidebarMenuButton aria-label="admin 的菜单" className="group-data-[collapsible=icon]:p-1.5!" />}>
        <Avatar className="-ml-1 size-7 group-data-[collapsible=icon]:ml-0"><AvatarFallback className="bg-sidebar-primary text-xs font-semibold text-sidebar-primary-foreground">A</AvatarFallback></Avatar>
        <span>admin</span><ChevronsUpDownIcon className="ml-auto group-data-[collapsible=icon]:hidden" />
      </DropdownMenuTrigger>
      <DropdownMenuContent side={isMobile ? "top" : "right"} align="end" sideOffset={8} className="w-52">
        <DropdownMenuGroup><DropdownMenuLabel>admin · 管理员</DropdownMenuLabel></DropdownMenuGroup>
        <DropdownMenuSeparator />
        <DropdownMenuGroup>
          <DropdownMenuSub>
            <DropdownMenuSubTrigger><SunMoonIcon />外观</DropdownMenuSubTrigger>
            <DropdownMenuSubContent>
              <DropdownMenuRadioGroup value={theme} onValueChange={(v) => setTheme(v as typeof theme)}>
                <DropdownMenuRadioItem value="system"><MonitorIcon />跟随系统</DropdownMenuRadioItem>
                <DropdownMenuRadioItem value="light"><SunIcon />浅色</DropdownMenuRadioItem>
                <DropdownMenuRadioItem value="dark"><MoonIcon />深色</DropdownMenuRadioItem>
              </DropdownMenuRadioGroup>
            </DropdownMenuSubContent>
          </DropdownMenuSub>
          <DropdownMenuItem onClick={() => toast("样板里没有做修改密码")}><KeyRoundIcon />修改密码</DropdownMenuItem>
        </DropdownMenuGroup>
        <DropdownMenuSeparator />
        <DropdownMenuGroup><DropdownMenuItem onClick={() => toast("样板里没有做登录")}><LogOutIcon />退出登录</DropdownMenuItem></DropdownMenuGroup>
      </DropdownMenuContent>
    </DropdownMenu>
    </SidebarMenuItem>
  )
}
