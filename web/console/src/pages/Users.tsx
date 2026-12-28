// SPDX-License-Identifier: Apache-2.0
import { CheckIcon, MinusIcon, Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useQuery } from '../api/query.ts'
import type { Role, User } from '../api/types.ts'
import { useProjects } from '../api/hooks.ts'
import { ROLE_LABEL, useCan, useUser } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { Ago, Btn, Load, MenuItem, PageHead, Panel, RowMenu, Tabs } from '../ui/basic.tsx'
import { Check, Choices, Field, FieldGroup, Input, Search, Toolbar, useSearch } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { DISABLED, ENABLED, Status } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'
import { MIN_LENGTH } from './Login.tsx'
import { IdentityTab } from './SettingsIdentity.tsx'
import { ServiceAccountsTab } from './ServiceAccounts.tsx'
import { GlobalSettingsForm } from './settingsTab.tsx'

const SOURCE_LABEL: Record<NonNullable<User['source']>, string> = { local: '本地', oidc: '单点登录', ldap: 'LDAP', service: '服务账号' }

const ROLES: readonly (readonly [Role, string])[] = [
  ['admin', '全部操作和全部项目。'],
  ['operator', '管理自己项目里的对象，以及模型和引擎；可以封锁、排空、维护节点。'],
  ['viewer', '只能查看自己项目里的对象，可以做连通性检查。'],
  ['user', '只用模型：看自己项目的服务，用体验页，看自己的用量。看不到部署和节点。'],
]
/** 每种能力和它需要的最低角色，依据 docs/design/07-api.md 的角色表。 */
const ABILITIES: readonly (readonly [string, Role])[] = [
  ['看自己项目的服务和调用代码，用体验页，看自己的用量', 'user'],
  ['看部署、节点、模型、事件，做连通性检查', 'viewer'],
  ['看自己项目的全部密钥和用量', 'viewer'],
  ['管理部署、服务、音色、压测', 'operator'],
  ['管理模型和引擎', 'operator'],
  ['封锁、排空、维护节点', 'operator'],
  ['添加、设置、移除节点', 'admin'],
  ['管理用户、服务账号、项目、资源池', 'admin'],
  ['管理 API 密钥、凭据、全局设置', 'admin'],
  ['查看全部项目和审计日志', 'admin'],
]
const TABS = [['users', '用户'], ['services', '服务账号'], ['roles', '角色'], ['identity', '企业账号登录']] as const

export function UsersPage({ tab }: { tab: string }) {
  const allowed = useCan('user.manage')
  const me = useUser()
  const query = useQuery(allowed ? 'users' : null, () => api('get', '/users'))
  const [editing, setEditing] = useState<User | 'new'>()
  const [adding, setAdding] = useState(false)
  const match = useSearch()
  if (!allowed) return <PageHead title="没有权限" sub="管理用户需要管理员角色。" />
  const remove = async (u: User) => {
    const ok = await confirmDialog({ title: `删除用户 ${u.name}？`, body: <p>这个用户会立刻退出登录。审计日志里的记录会保留。{u.source && u.source !== 'local' && '企业账号删除后，下次登录会重新创建。'}</p>, confirm: '删除', danger: true })
    if (ok) await act(() => api('delete', '/users/{name}', { path: { name: u.name } }), '已删除')
  }
  return (
    <>
      <PageHead title="用户与角色" sub="谁能登录，能看到哪些项目，能做什么。所有管理操作都会记进审计日志。" tabs={<Tabs current={tab} items={TABS.map(([key, text]) => [key, text, href('users', key)])} />}>
        {tab === 'users' && <Btn kind="primary" icon={Plus} onClick={() => setEditing('new')}>新建用户</Btn>}
        {tab === 'services' && <Btn kind="primary" icon={Plus} onClick={() => setAdding(true)}>新建服务账号</Btn>}
      </PageHead>
      {tab === 'services' && <ServiceAccountsTab creating={adding} onCreated={() => setAdding(false)} />}
      {tab === 'roles' && <Roles />}
      {tab === 'identity' && <GlobalSettingsForm view={IdentityTab} />}
      {tab === 'users' && <>
        <Toolbar><Search label="搜索用户名、来源、角色" /></Toolbar>
        <Load query={query}>
          {(items) => (
            <ListTable items={items.filter((u) => match(u.name, SOURCE_LABEL[u.source ?? 'local'], ROLE_LABEL[u.role]))} unit="个用户" empty="没有符合条件的用户" head={<tr><th>用户名</th><th>来源</th><th>角色</th><th>项目</th><th>状态</th><th>最近登录</th><th>创建</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
              {(u) => (
                <tr key={u.name}>
                  <td className="strong">{u.name} {u.name === me.name && <span className="tag">你</span>}</td>
                  <td className="small">{SOURCE_LABEL[u.source ?? 'local']}</td>
                  <td>{ROLE_LABEL[u.role]}</td>
                  <td className="small">{u.role === 'admin' ? <span className="muted">全部</span> : u.projects?.map((p) => (u.adminProjects?.includes(p) ? `${p}（项目管理员）` : p)).join('、') || <span className="muted">没有加入项目</span>}</td>
                  <td><Status info={u.disabled ? DISABLED : ENABLED} />{u.mustChangePassword && <div className="small muted">下次登录要改密码</div>}{u.paused && !u.disabled && <div className="small muted wrap">个人密钥已暂停：{u.paused}</div>}</td>
                  <td className="small muted">{u.lastLoginAt ? <Ago at={u.lastLoginAt} /> : '从未登录'}</td>
                  <td className="small muted"><Ago at={u.createdAt} /></td>
                  <td className="actions"><RowMenu name={u.name}><MenuItem onClick={() => setEditing(u)}>编辑</MenuItem><MenuItem danger disabled={u.name === me.name} title={u.name === me.name ? '不能删除自己' : undefined} onClick={() => remove(u)}>删除</MenuItem></RowMenu></td>
                </tr>
              )}
            </ListTable>
          )}
        </Load>
      </>}
      {editing && <UserDialog current={editing === 'new' ? undefined : editing} self={editing !== 'new' && editing.name === me.name} onClose={() => setEditing(undefined)} />}
    </>
  )
}

function Roles() {
  const roles = ROLES.map(([r]) => r)
  return (
    <Panel flush>
      <div className="data-table [&_td]:h-13">
        <table>
          <thead><tr><th>能做什么</th>{roles.map((r) => <th key={r} className="w-36 text-center!">{ROLE_LABEL[r]}</th>)}</tr></thead>
          <tbody>
            {ABILITIES.map(([text, need]) => (
              <tr key={text}>
                <td>{text}</td>
                {roles.map((r) => <td key={r}>{roles.indexOf(r) <= roles.indexOf(need) ? <CheckIcon className="mx-auto size-4" aria-label="可以" /> : <MinusIcon className="mx-auto size-4 text-muted-foreground opacity-50" aria-label="不可以" />}</td>)}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="hint px-5 pb-4">“项目管理员”不是角色，是项目成员身上的标记：什么角色都可以当，管这个项目里的成员和 API 密钥，不因此获得部署权限。在<a href={href('projects')}>项目</a>里指定。</p>
    </Panel>
  )
}

function UserDialog({ current, self, onClose }: { current?: User; self: boolean; onClose: () => void }) {
  const [name, setName] = useState(current?.name ?? '')
  const [role, setRole] = useState<Role>(current?.role ?? 'viewer')
  const [password, setPassword] = useState('')
  const [disabled, setDisabled] = useState(current?.disabled ?? false)
  const all = useProjects().data ?? []
  const [projects, setProjects] = useState<string[]>(current?.projects ?? ['default'])
  // 企业账号的角色和密码由目录决定，这里只能停用或补充项目
  const external = current !== undefined && (current.source ?? 'local') !== 'local'
  const weak = password !== '' && [...password].length < MIN_LENGTH
  const save = async () => {
    const body = { name: name.trim(), role, disabled, projects: role === 'admin' ? undefined : projects, password: password || undefined }
    const ok = await act(() => current ? api('put', '/users/{name}', { path: { name: current.name }, body }) : api('post', '/users', { body }), current ? '已保存' : `已创建用户 ${name}`, onClose)
    if (ok) onClose()
  }
  return (
    <Modal title={current ? `编辑 ${current.name}` : '新建用户'} onClose={onClose}>
      <Field label="用户名"><Input value={name} disabled={Boolean(current)} autoComplete="off" onChange={(e) => setName(e.target.value)} /></Field>
      <FieldGroup label="角色">
        <Choices label="角色" value={role} disabled={self || external} onChange={setRole} options={ROLES.map(([r, text]) => ({ value: r, title: ROLE_LABEL[r], text }))} />
        {(external || self) && <p className="hint">{external ? '由用户组映射决定，每次登录时更新。' : '不能修改自己的角色。'}</p>}
      </FieldGroup>
      {role === 'admin' ? <p className="hint">管理员能看到全部项目，不用加入。</p> : (
        <FieldGroup label="所在的项目">
          {all.map((p) => <Check key={p.name} checked={projects.includes(p.name)} onChange={(on) => setProjects(on ? [...projects, p.name] : projects.filter((x) => x !== p.name))}>{p.name}</Check>)}
          {external && <p className="hint">用户组映射带来的项目，下次登录会重新加上。</p>}
        </FieldGroup>
      )}
      {!external && (
        <Field label={current ? '重置密码（留空不改）' : '初始密码'} hint={`至少 ${MIN_LENGTH} 个字符。`}>
          <Input type="password" autoComplete="new-password" value={password} onChange={(e) => setPassword(e.target.value)} />
        </Field>
      )}
      {current && !self && <Check checked={disabled} onChange={setDisabled}>停用：不能登录，保留账号</Check>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="user.manage" disabled={!name.trim() || weak || (!current && !password)} onClick={save}>{current ? '保存' : '创建'}</Btn></ModalFoot>
    </Modal>
  )
}
