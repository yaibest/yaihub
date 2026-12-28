// SPDX-License-Identifier: Apache-2.0
import { useEffect } from 'react'
import { api } from './api/client.ts'
import { subscribeEvents } from './api/events.ts'
import { clearQueries, refreshAll, useQuery } from './api/query.ts'
import { useToken } from './api/session.ts'
import type { User } from './api/types.ts'
import { can, needText, useUser, UserContext } from './lib/permissions.ts'
import { useRoute } from './lib/router.ts'
import { AuditPage } from './pages/Audit.tsx'
import { BenchmarkPage, BenchmarksPage } from './pages/Benchmarks.tsx'
import { DeployPage } from './pages/Deploy.tsx'
import { DeploymentPage } from './pages/Deployment.tsx'
import { DeploymentFormPage } from './pages/DeploymentForm.tsx'
import { DeploymentsPage } from './pages/Deployments.tsx'
import { EnginesPage } from './pages/Engines.tsx'
import { HubPage } from './pages/Hub.tsx'
import { KeysPage } from './pages/Keys.tsx'
import { LoginPage, PasswordPage } from './pages/Login.tsx'
import { MyKeysPage } from './pages/MyKeys.tsx'
import { ModelPage, ModelsPage } from './pages/Models.tsx'
import { NodePage } from './pages/Node.tsx'
import { NodesPage } from './pages/Nodes.tsx'
import { OverviewPage } from './pages/Overview.tsx'
import { PlaygroundPage } from './pages/Playground.tsx'
import { PoolPage, PoolsPage } from './pages/Pools.tsx'
import { ProjectPage, ProjectsPage } from './pages/Projects.tsx'
import { RequestsPage } from './pages/Requests.tsx'
import { ServicesPage } from './pages/Services.tsx'
import { SettingsPage } from './pages/Settings.tsx'
import { TuningPage } from './pages/Tuning.tsx'
import { UsagePage } from './pages/Usage.tsx'
import { UsersPage } from './pages/Users.tsx'
import { VoicesPage } from './pages/Voices.tsx'
import { Load, PageHead } from './ui/basic.tsx'
import { DialogHost } from './ui/dialog.tsx'
import { pageFor, pageNeed } from './ui/nav.ts'
import { NoProject } from './ui/project.tsx'
import { Shell } from './ui/Shell.tsx'

export function Page() {
  const { page: asked, args, query } = useRoute()
  const [name] = args
  const user = useUser()
  const page = pageFor(user, asked)
  const need = pageNeed(page)
  if (need && !can(user, need)) return <PageHead title="没有权限" sub={`看这一页${needText(need)}。`} />
  const lonely = user.role !== 'admin' && !user.projects?.length
  if (lonely && (page === 'my-keys' || (user.role === 'user' && ['services', 'playground'].includes(page)))) return <NoProject />
  switch (page) {
    case 'overview':
      return <OverviewPage />
    case 'services':
      return <ServicesPage />
    case 'deployments':
      return name ? <DeploymentPage key={name} name={name} tab={args[1] ?? 'replicas'} /> : <DeploymentsPage />
    case 'hub':
      return <HubPage />
    case 'deploy':
      return <DeployPage key={`deploy?${query}`} query={query} />
    case 'deploy-new':
      return <DeploymentFormPage key={`new?${query}`} query={query} />
    case 'deploy-edit':
      return name ? <DeploymentFormPage key={name} name={name} /> : <DeploymentsPage />
    case 'models':
      return name ? <ModelPage key={name} id={name} /> : <ModelsPage />
    case 'nodes':
      return name ? <NodePage key={name} name={name} tab={args[1] ?? 'devices'} /> : <NodesPage />
    case 'engines':
      return <EnginesPage engine={name} version={args[1]} />
    case 'playground':
      return <PlaygroundPage initial={query.get('service') ?? undefined} />
    case 'my-keys':
      return <MyKeysPage />
    case 'keys':
      return <KeysPage />
    case 'voices':
      return <VoicesPage />
    case 'bench':
      return name ? <BenchmarkPage key={name} id={name} /> : <BenchmarksPage deployment={query.get('deployment') ?? undefined} />
    case 'tune':
      return name ? <TuningPage key={name} id={name} /> : <BenchmarksPage />
    case 'projects':
      return name ? <ProjectPage key={name} name={name} /> : <ProjectsPage />
    case 'pools':
      return name ? <PoolPage key={name} name={name} /> : <PoolsPage />
    case 'users':
      return <UsersPage tab={name ?? 'users'} />
    case 'audit':
      return <AuditPage />
    case 'usage':
      return <UsagePage />
    case 'requests':
      return <RequestsPage />
    case 'settings':
      return <SettingsPage tab={name ?? 'platform'} />
    default:
      return <PageHead title="没有这个页面" sub={<a href="#/">回到首页</a>} />
  }
}

function SignedIn({ user }: { user: User }) {
  const events = can(user, 'platform.read') // 使用者收不到事件，靠定时刷新
  useEffect(() => {
    if (!events) return
    // 一次变化常常连着几条事件，合并成一次刷新
    let timer: ReturnType<typeof setTimeout> | undefined
    const stop = subscribeEvents(() => {
      timer ??= setTimeout(() => {
        timer = undefined
        refreshAll()
      }, 500)
    })
    return () => {
      clearTimeout(timer)
      stop()
    }
  }, [events])
  return (
    <UserContext value={user}>
      <Shell><Page /></Shell>
    </UserContext>
  )
}

function Session() {
  const me = useQuery('me', () => api('get', '/me'), 60_000)
  return (
    <Load query={me}>
      {(user) => (user.mustChangePassword ? <PasswordPage name={user.name} /> : <SignedIn user={user} />)}
    </Load>
  )
}

export function App() {
  const token = useToken()
  // 单点登录回来的地址要先处理，即使还有旧的登录
  const returning = useRoute().page === 'login'
  useEffect(() => {
    // 换账号或退出时清掉上一个账号的数据。在清理函数里做，才不会丢掉登录页刚发出的读取
    if (token) return clearQueries
  }, [token])
  return (
    <>
      {token && !returning ? <Session key={token} /> : <LoginPage />}
      <DialogHost />
    </>
  )
}
