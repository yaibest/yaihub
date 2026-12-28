// SPDX-License-Identifier: Apache-2.0
// 项目相关的共用部分：列表上的项目筛选，表单里的项目选择。只有一个项目时都不显示。
import { useSyncExternalStore } from 'react'
import { useProjects } from '../api/hooks.ts'
import type { Project } from '../api/types.ts'
import { can, useUser, type Permission } from '../lib/permissions.ts'
import { PageHead } from './basic.tsx'
import { Field, Select } from './form.tsx'

const KEY = 'yaihub.project'
const listeners = new Set<() => void>()
const read = () => localStorage.getItem(KEY) ?? ''
const setChosen = (name: string) => {
  if (name) localStorage.setItem(KEY, name)
  else localStorage.removeItem(KEY)
  listeners.forEach((fn) => fn())
}
const subscribe = (fn: () => void) => {
  listeners.add(fn)
  return () => listeners.delete(fn)
}

interface Scope {
  /** 能看到的项目。 */
  projects: readonly Project[]
  /** 正在按哪个项目筛选；空表示全部。 */
  project: string
  /** 有多个项目，需要在界面上区分。 */
  many: boolean
  /** 只留下当前项目的对象。 */
  filter: <T extends { project?: string }>(items: readonly T[]) => readonly T[]
}

/** 各列表共用同一个筛选，换页时保持。记住的项目已经看不到时，按全部处理。 */
export function useProjectScope(): Scope {
  const chosen = useSyncExternalStore(subscribe, read)
  const projects = useProjects().data ?? []
  const project = projects.some((p) => p.name === chosen) ? chosen : ''
  return { projects, project, many: projects.length > 1, filter: (items) => (project ? items.filter((x) => x.project === project) : items) }
}

export function ProjectFilter() {
  const { projects, project, many } = useProjectScope()
  if (!many) return null
  return (
    <Select aria-label="项目" className="w-auto min-w-36" value={project} onChange={(e) => setChosen(e.target.value)}>
      <option value="">全部项目</option>
      {projects.map((p) => <option key={p.name}>{p.name}</option>)}
    </Select>
  )
}

/** 新建对象时默认选哪个项目：正在筛选的项目 → 用户所在的唯一项目 → default。need 是在项目里要有的权限。 */
export function useDefaultProject(need?: Permission): string {
  const scope = useProjectScope()
  const user = useUser()
  const fits = (name: string) => !need || can(user, need, name)
  const [project, projects] = [scope.project, scope.projects.filter((p) => fits(p.name))]
  if (project && fits(project)) return project
  const own = user.projects?.filter(fits)
  if (own?.length === 1) return own[0] ?? ''
  return projects.some((p) => p.name === 'default') ? 'default' : (projects[0]?.name ?? '')
}

/** 项目在创建时定下，之后只能由管理员移动。 */
export function ProjectField({ value, onChange, fixed, need, hint = fixed ? '要换项目，请由管理员在“项目”页里移动。' : undefined }: { value: string; onChange: (name: string) => void; fixed?: boolean; need?: Permission; hint?: string }) {
  const { projects: all, many } = useProjectScope()
  const user = useUser()
  const projects = all.filter((p) => !need || can(user, need, p.name))
  if (!many) return null
  return (
    <Field label="项目" hint={hint}>
      <Select value={value} disabled={fixed} onChange={(e) => onChange(e.target.value)}>
        {!projects.some((p) => p.name === value) && <option>{value}</option>}
        {projects.map((p) => <option key={p.name}>{p.name}</option>)}
      </Select>
    </Field>
  )
}

/** 体验页的使用人筛选。只有一个人（就是自己）时不显示。seen 是当前结果里出现过的人。 */
export function PersonFilter({ value, onChange, seen }: { value: string; onChange: (name: string) => void; seen: readonly (string | undefined)[] }) {
  const user = useUser()
  const { projects } = useProjectScope()
  const names = new Set([user.name, value, ...projects.flatMap((p) => p.members.map((m) => m.user)), ...seen])
  const people = [...names].filter((n): n is string => Boolean(n)).sort()
  if (people.length < 2) return null
  return (
    <Select aria-label="使用人" className="w-auto min-w-36" value={value} onChange={(e) => onChange(e.target.value)}>
      <option value="">全部使用人</option>
      {people.map((n) => <option key={n} value={n}>{n}</option>)}
    </Select>
  )
}

/** 还没有加入项目的使用者什么都看不到，告诉他找谁。 */
export function NoProject() {
  const user = useUser()
  return <PageHead title="还没有加入任何项目" sub={<>模型服务都属于某个项目。请让团队的项目管理员或平台管理员把你加进去，告诉他你的用户名：<b>{user.name}</b>。加好以后这里会自动刷新。</>} />
}
