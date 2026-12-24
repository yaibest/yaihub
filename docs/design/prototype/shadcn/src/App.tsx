import { ConstructionIcon } from "lucide-react"
import { AppShell } from "@/components/app-shell"
import { PageBody, PageHead } from "@/components/common"
import { Button } from "@/components/ui/button"
import { Empty, EmptyContent, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from "@/components/ui/empty"
import { Toaster } from "@/components/ui/sonner"
import { TooltipProvider } from "@/components/ui/tooltip"
import { RouterProvider } from "@/lib/router"
import { href, locate } from "@/nav"
import { AuditPage } from "@/pages/audit"
import { DeploymentsPage } from "@/pages/deployments"
import { OverviewPage } from "@/pages/overview"
import { ProjectsPage } from "@/pages/projects"
import { SettingsPage } from "@/pages/settings"
import { UsersPage } from "@/pages/users"

function Content({ page, tab }: { page: string; tab?: string }) {
  switch (page) {
    case "overview": return <OverviewPage />
    case "deployments": return <DeploymentsPage />
    case "projects": return <ProjectsPage />
    case "users": return <UsersPage tab={tab} />
    case "audit": return <AuditPage />
    case "settings": return <SettingsPage tab={tab} />
    default: return <NotInSample page={page} />
  }
}

export default function App() {
  return (
    <TooltipProvider>
      <RouterProvider>{([page = "", tab]) => <AppShell page={page}><Content page={page} tab={tab} /></AppShell>}</RouterProvider>
      <Toaster position="top-center" />
    </TooltipProvider>
  )
}

function NotInSample({ page }: { page: string }) {
  return (
    <>
      <PageHead title={locate(page).title} />
      <PageBody>
        <Empty className="rounded-2xl bg-card py-24 ring-1 ring-foreground/[0.07]">
          <EmptyHeader>
            <EmptyMedia variant="icon"><ConstructionIcon /></EmptyMedia>
            <EmptyTitle>样板里没有做这一页</EmptyTitle>
            <EmptyDescription>可以看的页面：总览、部署、项目、用户与角色、审计日志、系统设置。</EmptyDescription>
          </EmptyHeader>
          <EmptyContent><Button variant="outline" nativeButton={false} render={<a href={href("overview")} />}>回到总览</Button></EmptyContent>
        </Empty>
      </PageBody>
    </>
  )
}
