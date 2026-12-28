// SPDX-License-Identifier: Apache-2.0
// 角色权限，与 07 号文档的角色表一致。服务端会再次检查，这里只决定界面能不能点。
import { createContext, use } from 'react'
import type { Role, User } from '../api/types.ts'

const RANK: Record<Role, number> = { user: 0, viewer: 1, operator: 2, admin: 3 }
export const ROLE_LABEL: Record<Role, string> = { admin: '管理员', operator: '运维', viewer: '只读', user: '使用者' }

const NEED = {
  // 部署、节点、模型、事件这些平台内部的东西，使用者看不到
  'platform.read': 'viewer',
  'node.check': 'viewer',
  'node.operate': 'operator',
  'node.add': 'admin',
  'node.remove': 'admin',
  'node.settings': 'admin',
  'node.upgrade': 'admin',
  'device.mark': 'operator',
  'deployment.write': 'operator',
  'service.write': 'operator',
  'preset.write': 'operator',
  'model.write': 'operator',
  'engine.write': 'operator',
  'key.read': 'viewer',
  'key.write': 'admin',
  'member.write': 'admin',
  'project.read': 'viewer',
  'secret.write': 'admin',
  'settings.write': 'admin',
  'user.manage': 'admin',
  'audit.read': 'admin',
  'project.write': 'admin',
  'pool.write': 'admin',
  'voice.write': 'operator',
  'bench.write': 'operator',
} as const satisfies Record<string, Role>

export type Permission = keyof typeof NEED

/** 项目管理员在自己的项目里也有的权限，不看他的角色。 */
const PROJECT_ADMIN: readonly Permission[] = ['key.read', 'key.write', 'member.write', 'project.read']

type Who = Pick<User, 'role' | 'adminProjects'>

/** project 不写时，只要在任何一个项目里能做就算能做。 */
export const can = (user: Who, permission: Permission, project?: string): boolean =>
  RANK[user.role] >= RANK[NEED[permission]] ||
  (PROJECT_ADMIN.includes(permission) && (project === undefined ? Boolean(user.adminProjects?.length) : (user.adminProjects?.includes(project) ?? false)))

export const needText = (permission: Permission): string =>
  `需要${ROLE_LABEL[NEED[permission]]}角色${PROJECT_ADMIN.includes(permission) ? '，或者是这个项目的项目管理员' : ''}`

export const UserContext = createContext<User>({ name: '', role: 'user' })
export const useUser = (): User => use(UserContext)
export const useCan = (permission: Permission, project?: string): boolean => can(use(UserContext), permission, project)
