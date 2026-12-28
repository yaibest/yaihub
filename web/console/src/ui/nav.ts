// SPDX-License-Identifier: Apache-2.0
// 侧栏的两级菜单。
import { ActivityIcon, BoxesIcon, LayoutGridIcon, ServerIcon, SettingsIcon, type LucideIcon } from 'lucide-react'
import { can, type Permission } from '../lib/permissions.ts'
import type { Role } from '../api/types.ts'

export interface NavItem {
  page: string
  text: string
  need?: Permission
  /** 不在菜单里、但属于这一项的页面。 */
  also?: string[]
}
export interface NavGroup {
  text: string
  icon: LucideIcon
  /** 没有二级菜单的一级项。 */
  page?: string
  items?: NavItem[]
}

const NAV: NavGroup[] = [
  { text: '总览', icon: LayoutGridIcon, page: 'overview' },
  {
    text: '模型服务',
    icon: BoxesIcon,
    items: [
      { page: 'services', text: '服务' },
      { page: 'deployments', text: '部署', also: ['deploy-new', 'deploy-edit'] },
      { page: 'hub', text: '模型', also: ['models', 'deploy'] },
      { page: 'engines', text: '引擎' },
      { page: 'bench', text: '压测', also: ['tune'] },
    ],
  },
  {
    text: '算力资源',
    icon: ServerIcon,
    items: [
      { page: 'nodes', text: '节点' },
      { page: 'pools', text: '资源池' },
    ],
  },
  {
    text: '调用',
    icon: ActivityIcon,
    items: [
      { page: 'playground', text: '体验' },
      { page: 'voices', text: '音色' },
      { page: 'keys', text: 'API 密钥' },
      { page: 'usage', text: '用量' },
      { page: 'requests', text: '请求记录' },
    ],
  },
  {
    text: '系统管理',
    icon: SettingsIcon,
    items: [
      { page: 'projects', text: '项目' },
      { page: 'users', text: '用户与角色', need: 'user.manage' },
      { page: 'audit', text: '审计日志', need: 'audit.read' },
      { page: 'settings', text: '系统设置' },
    ],
  },
]

/** 只留下这个角色能看的。 */
export const navFor = (role: Role): NavGroup[] =>
  NAV.map((g) => ({ ...g, items: g.items?.filter((i) => !i.need || can(role, i.need)) }))
export const isOn = (item: NavItem, page: string): boolean => item.page === page || (item.also?.includes(page) ?? false)
