// SPDX-License-Identifier: Apache-2.0
// 角色权限，与 07 号文档的角色表一致。服务端会再次检查，这里只决定界面能不能点。
import { createContext, use } from 'react'
import type { Role, User } from '../api/types.ts'

const RANK: Record<Role, number> = { viewer: 0, operator: 1, admin: 2 }
export const ROLE_LABEL: Record<Role, string> = { admin: '管理员', operator: '运维', viewer: '只读' }

const NEED = {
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
  'key.write': 'admin',
  'playground.use': 'operator',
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

export const can = (role: Role, permission: Permission): boolean => RANK[role] >= RANK[NEED[permission]]
export const needText = (permission: Permission): string => `需要${ROLE_LABEL[NEED[permission]]}角色`

export const UserContext = createContext<User>({ name: '', role: 'viewer' })
export const useUser = (): User => use(UserContext)
export const useCan = (permission: Permission): boolean => can(use(UserContext).role, permission)
