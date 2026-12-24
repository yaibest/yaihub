// SPDX-License-Identifier: Apache-2.0
import { Plus } from 'lucide-react'
import { useDeployments } from '../api/hooks.ts'
import { href } from '../lib/router.ts'
import { LinkBtn, Load, PageHead } from '../ui/basic.tsx'
import { Search, Toolbar, useSearch } from '../ui/form.tsx'
import { DeploymentTable } from '../ui/deployments.tsx'
import { ProjectFilter, useProjectScope } from '../ui/project.tsx'

export function DeploymentsPage() {
  const query = useDeployments()
  const { filter, project } = useProjectScope()
  const match = useSearch()
  return (
    <>
      <PageHead title="部署" sub="部署就是用某个引擎版本运行某个模型。修改部署会产生新修订并滚动更新。">
        <LinkBtn kind="primary" icon={Plus} to={href('deploy-new')} need="deployment.write">新建部署</LinkBtn>
      </PageHead>
      <Toolbar><Search label="搜索名字、模型、引擎" /><ProjectFilter /></Toolbar>
      <Load query={query}>
        {(items) => {
          const own = filter(items)
          return <DeploymentTable items={own.filter((d) => match(d.name, d.spec.model.id, d.spec.engine))} empty={own.length ? '没有符合条件的部署' : project && items.length ? '这个项目里还没有部署。' : '还没有部署。选一个模型和引擎就能开始。'} />
        }}
      </Load>
    </>
  )
}
