// SPDX-License-Identifier: Apache-2.0
// 侧栏的两级菜单。
import { ActivityIcon, BoxesIcon, LayoutGridIcon, ServerIcon, SettingsIcon, type LucideIcon } from 'lucide-react'
import { can, type Permission } from '../lib/permissions.ts'
import type { User } from '../api/types.ts'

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
  need?: Permission
  items?: NavItem[]
}

const NAV: NavGroup[] = [
  { text: '总览', icon: LayoutGridIcon, page: 'overview', need: 'platform.read' },
  {
    text: '模型服务',
    icon: BoxesIcon,
    items: [
      { page: 'services', text: '服务' },
      { page: 'deployments', text: '部署', need: 'platform.read', also: ['deploy-new', 'deploy-edit'] },
      { page: 'hub', text: '模型', need: 'platform.read', also: ['models', 'deploy'] },
      { page: 'engines', text: '引擎', need: 'platform.read' },
      { page: 'bench', text: '压测', need: 'platform.read', also: ['tune'] },
    ],
  },
  {
    text: '算力资源',
    icon: ServerIcon,
    items: [
      { page: 'nodes', text: '节点', need: 'platform.read' },
      { page: 'pools', text: '资源池', need: 'platform.read' },
    ],
  },
  {
    text: '调用',
    icon: ActivityIcon,
    items: [
      { page: 'playground', text: '体验' },
      { page: 'voices', text: '音色', need: 'platform.read' },
      { page: 'my-keys', text: '我的密钥' },
      { page: 'keys', text: 'API 密钥', need: 'key.read' },
      { page: 'usage', text: '用量' },
      { page: 'requests', text: '请求记录' },
    ],
  },
  {
    text: '系统管理',
    icon: SettingsIcon,
    items: [
      { page: 'projects', text: '项目', need: 'project.read' },
      { page: 'users', text: '用户与角色', need: 'user.manage' },
      { page: 'audit', text: '审计日志', need: 'audit.read' },
      { page: 'settings', text: '系统设置', need: 'platform.read' },
    ],
  },
]

/** 只留下这个人能看的。 */
export const navFor = (user: User): NavGroup[] =>
  NAV.filter((g) => !g.need || can(user, g.need))
    .map((g) => ({ ...g, items: g.items?.filter((i) => !i.need || can(user, i.need)) }))
    .filter((g) => g.page || g.items?.length)

/** 地址里的页面对这个人是哪一页。使用者没有总览，进来先看自己的密钥。 */
export const pageFor = (user: User, asked: string): string => (asked === 'overview' && !can(user, 'platform.read') ? 'my-keys' : asked)

/** 打开一个页面需要的权限；链接可能是别人发来的，菜单里没有也会打开。 */
export function pageNeed(page: string): Permission | undefined {
  for (const g of NAV) {
    if (g.page === page) return g.need
    const item = g.items?.find((i) => isOn(i, page))
    if (item) return item.need
  }
  return undefined
}
export const isOn = (item: NavItem, page: string): boolean => item.page === page || (item.also?.includes(page) ?? false)
