// SPDX-License-Identifier: Apache-2.0
// 项目相关的共用部分：列表上的项目筛选，表单里的项目选择。只有一个项目时都不显示。
import { useSyncExternalStore } from 'react'
import { useProjects } from '../api/hooks.ts'
import type { Project } from '../api/types.ts'
import { useUser } from '../lib/permissions.ts'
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

/** 新建对象时默认选哪个项目：正在筛选的项目 → 用户所在的唯一项目 → default。 */
export function useDefaultProject(): string {
  const { projects, project } = useProjectScope()
  const user = useUser()
  if (project) return project
  if (user.projects?.length === 1) return user.projects[0] ?? ''
  return projects.some((p) => p.name === 'default') ? 'default' : (projects[0]?.name ?? '')
}

/** 项目在创建时定下，之后只能由管理员移动。 */
export function ProjectField({ value, onChange, fixed }: { value: string; onChange: (name: string) => void; fixed?: boolean }) {
  const { projects, many } = useProjectScope()
  if (!many) return null
  return (
    <Field label="项目" hint={fixed ? '要换项目，请由管理员在“项目”页里移动。' : undefined}>
      <Select value={value} disabled={fixed} onChange={(e) => onChange(e.target.value)}>
        {!projects.some((p) => p.name === value) && <option>{value}</option>}
        {projects.map((p) => <option key={p.name}>{p.name}</option>)}
      </Select>
    </Field>
  )
}
