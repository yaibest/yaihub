// SPDX-License-Identifier: Apache-2.0
// 项目：成员、卡数配额、可用的资源池、调用限额和额度。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useCurrency, useDeployments, usePools, useProjects, useSecrets, useServices, useVoices } from '../api/hooks.ts'
import { useFreshQuery, useQuery } from '../api/query.ts'
import type { Limits, Project, ProjectMember } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { num } from '../lib/format.ts'
import { ROLE_LABEL, useCan, useUser } from '../lib/permissions.ts'
import { go, href } from '../lib/router.ts'
import { Btn, Empty, Load, MenuItem, Meter, Note, PageHead, Panel, RowMenu } from '../ui/basic.tsx'
import { Check, Choices, Field, Input } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { fromQuotaForm, QuotaFields, quotaText, QuotaUse, toQuotaForm } from '../ui/quota.tsx'
import { DISABLED, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

const LIMITS = [
  ['rpm', '每分钟请求数'], ['tpm', '每分钟 token 数'], ['ipm', '每分钟图片张数'], ['maxInflight', '在途请求数'], ['maxSessions', '实时会话数'],
] as const satisfies readonly (readonly [keyof Limits, string])[]

export const limitsText = (limits: Limits | undefined): string =>
  LIMITS.filter(([key]) => limits?.[key]).map(([key, text]) => `${text} ${num(limits?.[key])}`).join('，') || '不限'

export function Quota({ project }: { project: Project }) {
  if (!project.deviceQuota) return <span className="nowrap">{num(project.devicesUsed)} 张 <span className="muted">/ 不限</span></span>
  return (
    <span className="row tight">
      <Meter value={project.devicesUsed / project.deviceQuota} width={80} label="配额占用" />
      <span className="num">{num(project.devicesUsed)} / {num(project.deviceQuota)} 张</span>
    </span>
  )
}

const ProjectQuota = ({ project: p }: { project: Project }) => (p.quotaUsed ? <QuotaUse quota={p.quota} used={p.quotaUsed} label={`项目 ${p.name} `} /> : <>不限</>)

export function ProjectsPage() {
  const query = useProjects()
  const platform = useCan('platform.read')
  const [creating, setCreating] = useState(false)
  return (
    <>
      <PageHead title="项目" sub="部署、服务、API 密钥、凭据、音色都属于一个项目。成员只能看到自己项目里的对象，管理员能看到全部。">
        {platform && <Btn kind="primary" icon={Plus} need="project.write" onClick={() => setCreating(true)}>新建项目</Btn>}
      </PageHead>
      <Load query={query}>
        {(items) => (
          <ListTable items={items} unit="个项目" empty="你还没有加入任何项目，请联系管理员。" head={<tr><th>项目</th>{platform && <><th>加速卡</th><th>资源池</th></>}<th>调用限额</th><th>额度</th>{platform && <th className="num">部署</th>}<th className="num">服务</th><th className="num">成员</th></tr>}>
            {(p) => (
              <tr key={p.name} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('projects', p.name))}>
                <td><a className="entity" href={href('projects', p.name)}>{p.name}</a><div className="small muted">{p.description}</div></td>
                {platform && <><td><Quota project={p} /></td><td className="small">{p.pools?.join('、') || <span className="muted">全部</span>}</td></>}
                <td className="small">{limitsText(p.limits)}</td>
                <td className="small"><ProjectQuota project={p} /></td>
                {platform && <td className="num">{num(p.deployments ?? 0)}</td>}
                <td className="num">{num(p.services ?? 0)}</td>
                <td className="num">{num(p.members.length)}</td>
              </tr>
            )}
          </ListTable>
        )}
      </Load>
      {creating && <ProjectDialog onClose={() => setCreating(false)} />}
    </>
  )
}

export function ProjectPage({ name }: { name: string }) {
  const query = useQuery(`project/${name}`, () => api('get', '/projects/{name}', { path: { name } }))
  const [open, setOpen] = useState<'edit' | 'move'>()
  const platform = useCan('platform.read')
  return (
    <Load query={query}>
      {(p) => {
        const objects = (p.deployments ?? 0) + (p.services ?? 0) + (p.apiKeys ?? 0) + (p.secrets ?? 0)
        const remove = async () => {
          const ok = await confirmDialog({ title: `删除项目 ${name}？`, body: <p>成员关系、限额和额度会一起删除。</p>, confirm: '删除', danger: true })
          if (ok && (await act(() => api('delete', '/projects/{name}', { path: { name } }), '已删除'))) go(href('projects'))
        }
        return (
          <>
            <PageHead
              crumb={{ to: href('projects'), text: '项目' }}
              title={p.name}
              sub={p.description}
              facts={!platform ? [['调用限额', limitsText(p.limits)], ['额度', <ProjectQuota key="u" project={p} />], ['对象', `${p.services ?? 0} 个服务，${p.apiKeys ?? 0} 个 API 密钥`]] : [
                ['加速卡', <Quota key="q" project={p} />],
                ['资源池', p.pools?.join('、') || '全部'],
                ['调用限额', limitsText(p.limits)],
                ['额度', <ProjectQuota key="u" project={p} />],
                ['对象', `${p.deployments ?? 0} 个部署，${p.services ?? 0} 个服务，${p.apiKeys ?? 0} 个 API 密钥，${p.secrets ?? 0} 个凭据`],
              ]}
            >
              {platform && <><Btn need="project.write" onClick={() => setOpen('move')}>移入对象</Btn>
              <Btn need="project.write" onClick={() => setOpen('edit')}>编辑</Btn>
              <Btn need="project.write" kind="danger" disabled={name === 'default' || objects > 0} title={name === 'default' ? '默认项目不能删除' : objects > 0 ? '里面还有对象，先删除或移走' : undefined} onClick={remove}>删除</Btn></>}
            </PageHead>
            {p.deviceQuota > 0 && p.devicesUsed >= p.deviceQuota && <Note status={WARN}>卡数配额已经用完。新的副本会等待，直到配额空出来或被调大。</Note>}
            <Members project={p} />
            {open === 'edit' && <ProjectDialog name={name} onClose={() => setOpen(undefined)} />}
            {open === 'move' && <MoveDialog name={name} onClose={() => setOpen(undefined)} />}
          </>
        )
      }}
    </Load>
  )
}

/** 成员和他们在这个项目里的标记。项目管理员也能改。 */
function Members({ project }: { project: Project }) {
  const me = useUser()
  const currency = useCurrency()
  const manages = useCan('member.write', project.name)
  const [adding, setAdding] = useState(false)
  const [quota, setQuota] = useState<ProjectMember | 'everyone'>()
  const path = (user: string) => ({ path: { name: project.name, user } })
  const setSelfService = (keys: boolean) => act(() => api('put', '/projects/{name}/self-service', { path: { name: project.name }, body: { keys } }), keys ? '成员可以自己建密钥了' : '已关掉密钥自助')
  const mark = (m: ProjectMember, patch: { admin?: boolean; disabled?: boolean }, done: string) =>
    act(() => api('put', '/projects/{name}/members/{user}', { ...path(m.user), body: { admin: m.admin ?? false, disabled: m.disabled ?? false, quota: m.quota ?? undefined, ...patch } }), done)
  const suspend = async (m: ProjectMember) => {
    const ok = await confirmDialog({ title: `在 ${project.name} 里停用 ${m.user}？`, body: <p>他马上看不到这个项目，也不能用体验页调用它的服务。别的项目不受影响，恢复后照旧。</p>, confirm: '停用', danger: true })
    if (ok) await mark(m, { disabled: true }, '已停用')
  }
  const remove = async (m: ProjectMember) => {
    const ok = await confirmDialog({ title: `把 ${m.user} 移出 ${project.name}？`, body: <p>他马上看不到这个项目。账号和别的项目不受影响。</p>, confirm: '移出', danger: true })
    if (ok) await act(() => api('delete', '/projects/{name}/members/{user}', path(m.user)), '已移出')
  }
  return (
    <Panel title="成员" note="角色是全局的，由管理员在“用户与角色”里改。项目管理员可以管成员和 API 密钥。" actions={<Btn small icon={Plus} need="member.write" project={project.name} onClick={() => setAdding(true)}>加入成员</Btn>}>
      {project.members.length === 0 ? <Empty>还没有成员。管理员不用加入也能看到。</Empty> : project.members.map((m) => {
        const self = m.user === me.name && me.role !== 'admin'
        const locked = self ? '不能改自己的，请让另一位项目管理员或管理员来改' : undefined
        const menu = { need: 'member.write', project: project.name } as const
        return (
          <div className="item" key={m.user}>
            <span className="row min-w-0 flex-1"><b>{m.user}</b><span className="small muted">{m.role && ROLE_LABEL[m.role]}</span>{m.admin && <span className="tag">项目管理员</span>}{m.fromGroup && <span className="tag">来自用户组</span>}{m.disabled && <Status info={DISABLED} />}{m.quota && <span className="small muted">单独定的额度：{quotaText(m.quota, currency)}</span>}</span>
            <QuotaUse quota={m.quota ?? project.personQuota} used={m.quotaUsed} label={`${m.user} `} column />
            <RowMenu name={m.user}>
              <MenuItem {...menu} disabled={self} title={locked} onClick={() => mark(m, { admin: !m.admin }, m.admin ? '已取消' : '已设为项目管理员')}>{m.admin ? '取消项目管理员' : '设为项目管理员'}</MenuItem>
              <MenuItem {...menu} onClick={() => setQuota(m)}>单独定额度</MenuItem>
              {m.disabled
                ? <MenuItem {...menu} onClick={() => mark(m, { disabled: false }, '已恢复')}>恢复</MenuItem>
                : <MenuItem {...menu} disabled={self || m.role === 'admin'} title={m.role === 'admin' ? '管理员能管全部项目，不能只在这里停用' : locked} onClick={() => suspend(m)}>在这个项目里停用</MenuItem>}
              <MenuItem {...menu} danger disabled={self || m.fromGroup} title={m.fromGroup ? '由用户组带进来的，移出后下次登录又会加入。要改用户组，或先停用他' : locked} onClick={() => remove(m)}>移出项目</MenuItem>
            </RowMenu>
          </div>
        )
      })}
      <div className="item">
        <span className="min-w-0 flex-1">每个人的额度：{quotaText(project.personQuota, currency)} <span className="muted">体验页和个人密钥合在一起算。单独定过的人按自己的算</span></span>
        <Btn small need="member.write" project={project.name} onClick={() => setQuota('everyone')}>修改</Btn>
      </div>
      <Check checked={project.selfService ?? false} disabled={!manages} onChange={setSelfService}>成员可以自己建个人密钥 <span className="muted">默认 90 天有效，人走了就停。关掉以后，已有的不受影响</span></Check>
      {quota && <PersonQuota project={project} member={quota === 'everyone' ? undefined : quota} onClose={() => setQuota(undefined)} />}
      {adding && <AddMember project={project} onClose={() => setAdding(false)} />}
    </Panel>
  )
}

/** 每个人的默认额度；给了 member 时，是单独给他定的。 */
function PersonQuota({ project, member, onClose }: { project: Project; member?: ProjectMember; onClose: () => void }) {
  const currency = useCurrency()
  const [own, setOwn] = useState<'default' | 'own'>(member && !member.quota ? 'default' : 'own')
  const [form, setForm] = useState(() => toQuotaForm(member ? (member.quota ?? project.personQuota) : project.personQuota))
  const save = async () => {
    const quota = fromQuotaForm(form)
    const ok = await act(() => member
      ? api('put', '/projects/{name}/members/{user}', { path: { name: project.name, user: member.user }, body: { admin: member.admin ?? false, disabled: member.disabled ?? false, quota: own === 'own' ? quota : undefined } })
      : api('put', '/projects/{name}/person-quota', { path: { name: project.name }, body: quota }), '额度已保存，几秒内生效')
    if (ok) onClose()
  }
  return (
    <Modal title={member ? `${member.user} 在 ${project.name} 里的额度` : `${project.name} 里每个人的额度`} onClose={onClose}>
      {member && <Choices label="用哪一份" value={own} onChange={setOwn} options={[{ value: 'default', title: '和大家一样', text: quotaText(project.personQuota, currency) }, { value: 'own', title: '单独定' }]} />}
      {own === 'own' && <QuotaFields form={form} onChange={setForm} />}
      <p className="hint">0 为不限。{project.quota?.period && `整个项目还有自己的额度（${quotaText(project.quota, currency)}），先用完的那个先停。`}</p>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="member.write" project={project.name} onClick={save}>保存</Btn></ModalFoot>
    </Modal>
  )
}

function AddMember({ project, onClose }: { project: Project; onClose: () => void }) {
  // 只有管理员能列出全部用户；项目管理员要自己填用户名
  const users = useQuery(useCan('user.manage') ? 'users' : null, () => api('get', '/users')).data ?? []
  const inside = new Set(project.members.map((m) => m.user))
  const [name, setName] = useState('')
  const [admin, setAdmin] = useState(false)
  const user = name.trim()
  const add = async () => {
    const ok = await act(() => api('put', '/projects/{name}/members/{user}', { path: { name: project.name, user }, body: { admin } }), `已加入 ${user}`)
    if (ok) onClose()
  }
  return (
    <Modal title={`把人加入 ${project.name}`} size="sm" onClose={onClose}>
      <Field label="用户名" hint={inside.has(user) ? '他已经在这个项目里了。' : '要先有账号。用企业账号的人登录过一次就有了，用户名在他自己的账号菜单里。'}>
        <Input list="users" autoComplete="off" value={name} onChange={(e) => setName(e.target.value)} />
      </Field>
      <datalist id="users">{users.filter((u) => !inside.has(u.name)).map((u) => <option key={u.name} value={u.name}>{ROLE_LABEL[u.role]}</option>)}</datalist>
      <Check checked={admin} onChange={setAdmin}>项目管理员：可以管这个项目的成员和 API 密钥</Check>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="member.write" project={project.name} disabled={!user || inside.has(user)} onClick={add}>加入</Btn></ModalFoot>
    </Modal>
  )
}

function ProjectDialog({ name, onClose }: { name?: string; onClose: () => void }) {
  return (
    <Modal title={name ? `编辑项目 ${name}` : '新建项目'} size="lg" onClose={onClose}>
      {name ? <EditProject name={name} onClose={onClose} /> : <ProjectForm onClose={onClose} />}
    </Modal>
  )
}

function EditProject({ name, onClose }: { name: string; onClose: () => void }) {
  const { query, generation, reload } = useFreshQuery(`project/${name}`, () => api('get', '/projects/{name}', { path: { name } }))
  return <Load query={query}>{(p) => <ProjectForm key={generation} current={p} onReload={reload} onClose={onClose} />}</Load>
}

const count = (text: string) => Math.max(0, Math.floor(Number(text) || 0))

function ProjectForm({ current, onReload, onClose }: { current?: Project; onReload?: () => void; onClose: () => void }) {
  const pools = usePools().data ?? []
  const canUsers = useCan('user.manage')
  const users = useQuery(canUsers ? 'users' : null, () => api('get', '/users')).data ?? []
  const [name, setName] = useState(current?.name ?? '')
  const [description, setDescription] = useState(current?.description ?? '')
  const [quota, setQuota] = useState(String(current?.deviceQuota ?? 0))
  const [usage, setUsage] = useState(() => toQuotaForm(current?.quota))
  const [limits, setLimits] = useState(() => Object.fromEntries(LIMITS.map(([key]) => [key, String(current?.limits?.[key] ?? 0)])))
  const [some, setSome] = useState(Boolean(current?.pools?.length))
  const [allowed, setAllowed] = useState<string[]>(current?.pools ?? [])
  // 用户组带来的成员由登录时更新，这里只改手动加入的
  const fromGroup = new Set(current?.members.filter((m) => m.fromGroup).map((m) => m.user))
  const [members, setMembers] = useState<string[]>(() => current?.members.filter((m) => !m.fromGroup).map((m) => m.user) ?? [])
  const [text, setText] = useState('')
  const toggle = (list: string[], item: string, on: boolean) => (on ? [...list, item] : list.filter((x) => x !== item))
  const save = async () => {
    const body = {
      name: name.trim(),
      version: current?.version,
      description: description.trim(),
      deviceQuota: count(quota),
      pools: some ? allowed : [],
      limits: Object.fromEntries(LIMITS.map(([key]) => [key, count(limits[key] ?? '')])),
      quota: fromQuotaForm(usage),
      members,
    }
    const ok = await act(
      () => current ? api('put', '/projects/{name}', { path: { name: current.name }, body }) : api('post', '/projects', { body }),
      current ? '已保存' : `已创建项目 ${body.name}`,
      onReload,
    )
    if (!ok) return
    onClose()
    if (!current) go(href('projects', body.name))
  }
  const people = users.filter((u) => u.role !== 'admin')
  const shown = people.filter((u) => u.name.toLowerCase().includes(text.trim().toLowerCase()))
  return (
    <>
      <div className="-mx-6 mt-0 border-t sm:-mx-8 md:grid md:h-[min(34rem,calc(100svh-17rem))] md:grid-cols-[minmax(0,1fr)_20rem]">
        <div className="px-6 py-5 sm:px-8 md:overflow-y-auto [&>:first-child]:mt-0">
          <div className="grid2">
            <Field label="名字"><Input value={name} disabled={Boolean(current)} placeholder="speech" onChange={(e) => setName(e.target.value)} /></Field>
            <Field label="说明"><Input value={description} onChange={(e) => setDescription(e.target.value)} /></Field>
          </div>
          <Field label="卡数配额（0 为不限）" hint="只计算正占着卡的副本。调小时不会停掉已在运行的副本，新的副本会等待。"><Input type="number" min={0} value={quota} onChange={(e) => setQuota(e.target.value)} /></Field>
          <Check checked={some} onChange={setSome}>只能使用指定的资源池</Check>
          {some && <div className="inset">{pools.map((p) => <Check key={p.name} checked={allowed.includes(p.name)} onChange={(on) => setAllowed(toggle(allowed, p.name, on))}>{p.name} <span className="muted">{p.devices} 张卡</span></Check>)}</div>}
          <h3 className="subhead">调用限额（整个项目合计，0 为不限）</h3>
          <div className="grid2">
            {LIMITS.map(([key, label]) => <Field key={key} label={label}><Input type="number" min={0} value={limits[key]} onChange={(e) => setLimits({ ...limits, [key]: e.target.value })} /></Field>)}
          </div>
          <h3 className="subhead">额度（一天或一个月一共能用多少，0 为不限）</h3>
          <QuotaFields form={usage} onChange={setUsage} />
        </div>
        <div className="flex min-h-0 flex-col border-t bg-muted/50 md:border-t-0 md:border-l">
          <div className="flex shrink-0 flex-col gap-3 px-5 pt-5 pb-2">
            <div className="flex items-baseline justify-between"><h3 className="font-medium">成员</h3><span className="num small muted">已选 {members.length} / {people.length}</span></div>
            {people.length > 8 && <Input aria-label="搜索成员" placeholder="搜索用户名" value={text} onChange={(e) => setText(e.target.value)} />}
          </div>
          <div className="px-5 pb-5 max-md:max-h-72 max-md:overflow-y-auto md:min-h-0 md:flex-1 md:overflow-y-auto">
            {shown.map((u) => fromGroup.has(u.name) && !members.includes(u.name)
              ? <Check key={u.name} checked disabled onChange={() => undefined}>{u.name} <span className="muted">来自用户组</span></Check>
              : <Check key={u.name} checked={members.includes(u.name)} onChange={(on) => setMembers(toggle(members, u.name, on))}>{u.name} <span className="muted">{ROLE_LABEL[u.role]}</span></Check>)}
            {people.length === 0 && <p className="hint">还没有管理员以外的用户</p>}
            {people.length > 0 && shown.length === 0 && <p className="hint">没有找到</p>}
          </div>
        </div>
      </div>
      <ModalFoot flush>
        <Btn kind="ghost" onClick={onClose}>取消</Btn>
        <Btn kind="primary" need="project.write" disabled={!NAME_RULE.test(name.trim()) || (some && allowed.length === 0)} onClick={save}>{current ? '保存' : '创建'}</Btn>
      </ModalFoot>
    </>
  )
}

function MoveDialog({ name, onClose }: { name: string; onClose: () => void }) {
  const others = <T extends { project?: string }>(items: readonly T[] | undefined) => (items ?? []).filter((x) => x.project !== name)
  const keys = useQuery('api-keys', () => api('get', '/api-keys')).data
  const groups = [
    ['deployments', '部署', others(useDeployments().data).map((d) => [d.name, d.name, d.project] as const)],
    ['services', '服务', others(useServices().data).map((s) => [s.name, s.name, s.project] as const)],
    ['secrets', '凭据', others(useSecrets().data).map((s) => [s.name, s.name, s.project] as const)],
    ['voices', '音色', others(useVoices().data).map((v) => [v.name, v.name, v.project] as const)],
    ['apiKeys', 'API 密钥', others(keys?.filter((k) => !k.revoked && !k.person)).map((k) => [k.id, k.name, k.project] as const)],
  ] as const
  const [chosen, setChosen] = useState<Record<(typeof groups)[number][0], string[]>>({ deployments: [], services: [], secrets: [], voices: [], apiKeys: [] })
  const total = Object.values(chosen).reduce((n, list) => n + list.length, 0)
  const move = async () => {
    const ok = await act(() => api('post', '/projects/{name}/move', { path: { name }, body: chosen }), `已移入 ${total} 个对象`)
    if (ok) onClose()
  }
  return (
    <Modal title={`把对象移入 ${name}`} onClose={onClose}>
      <p className="hint">服务和它的部署、部署和它的凭据必须在同一个项目里，所以要一起选。音色限定了服务时也一样。移动不重启副本；历史事件会跟着移过来，已有的用量还算在原来的项目里。</p>
      {groups.map(([key, text, items]) => items.length > 0 && (
        <div key={key}>
          <h3 className="subhead">{text}</h3>
          <div className="inset">
            {items.map(([id, title, project]) => (
              <Check key={id} checked={chosen[key].includes(id)} onChange={(on) => setChosen({ ...chosen, [key]: on ? [...chosen[key], id] : chosen[key].filter((x) => x !== id) })}>
                {title} <span className="muted">现在在 {project}</span>
              </Check>
            ))}
          </div>
        </div>
      ))}
      {groups.every(([, , items]) => items.length === 0) && <Empty>其他项目里没有对象</Empty>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="project.write" disabled={total === 0} onClick={move}>移入</Btn></ModalFoot>
    </Modal>
  )
}
