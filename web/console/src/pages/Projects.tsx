// SPDX-License-Identifier: Apache-2.0
// 项目：成员、卡数配额、可用的资源池和调用限额。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, usePools, useProjects, useSecrets, useServices, useVoices } from '../api/hooks.ts'
import { useFreshQuery, useQuery } from '../api/query.ts'
import type { Limits, Project } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { num } from '../lib/format.ts'
import { ROLE_LABEL, useCan } from '../lib/permissions.ts'
import { go, href } from '../lib/router.ts'
import { Btn, Empty, Load, Meter, Note, PageHead, Panel } from '../ui/basic.tsx'
import { Check, Field, Input } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { WARN } from '../ui/status.tsx'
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

export function ProjectsPage() {
  const query = useProjects()
  const [creating, setCreating] = useState(false)
  return (
    <>
      <PageHead title="项目" sub="部署、服务、API 密钥、凭据、音色都属于一个项目。成员只能看到自己项目里的对象，管理员能看到全部。">
        <Btn kind="primary" icon={Plus} need="project.write" onClick={() => setCreating(true)}>新建项目</Btn>
      </PageHead>
      <Load query={query}>
        {(items) => (
          <ListTable items={items} unit="个项目" empty="你还没有加入任何项目，请联系管理员。" head={<tr><th>项目</th><th>加速卡</th><th>资源池</th><th>调用限额</th><th className="num">部署</th><th className="num">服务</th><th className="num">成员</th></tr>}>
            {(p) => (
              <tr key={p.name} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('projects', p.name))}>
                <td><a className="entity" href={href('projects', p.name)}>{p.name}</a><div className="small muted">{p.description}</div></td>
                <td><Quota project={p} /></td>
                <td className="small">{p.pools?.join('、') || <span className="muted">全部</span>}</td>
                <td className="small">{limitsText(p.limits)}</td>
                <td className="num">{num(p.deployments ?? 0)}</td>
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
  return (
    <Load query={query}>
      {(p) => {
        const objects = (p.deployments ?? 0) + (p.services ?? 0) + (p.apiKeys ?? 0) + (p.secrets ?? 0)
        const remove = async () => {
          const ok = await confirmDialog({ title: `删除项目 ${name}？`, body: <p>成员关系和限额会一起删除。</p>, confirm: '删除', danger: true })
          if (ok && (await act(() => api('delete', '/projects/{name}', { path: { name } }), '已删除'))) go(href('projects'))
        }
        return (
          <>
            <PageHead
              crumb={{ to: href('projects'), text: '项目' }}
              title={p.name}
              sub={p.description}
              facts={[
                ['加速卡', <Quota key="q" project={p} />],
                ['资源池', p.pools?.join('、') || '全部'],
                ['调用限额', limitsText(p.limits)],
                ['对象', `${p.deployments ?? 0} 个部署，${p.services ?? 0} 个服务，${p.apiKeys ?? 0} 个 API 密钥，${p.secrets ?? 0} 个凭据`],
              ]}
            >
              <Btn need="project.write" onClick={() => setOpen('move')}>移入对象</Btn>
              <Btn need="project.write" onClick={() => setOpen('edit')}>编辑</Btn>
              <Btn need="project.write" kind="danger" disabled={name === 'default' || objects > 0} title={name === 'default' ? '默认项目不能删除' : objects > 0 ? '里面还有对象，先删除或移走' : undefined} onClick={remove}>删除</Btn>
            </PageHead>
            {p.deviceQuota > 0 && p.devicesUsed >= p.deviceQuota && <Note status={WARN}>卡数配额已经用完。新的副本会等待，直到配额空出来或被调大。</Note>}
            <Panel title="成员" note="角色是全局的，在“用户与角色”里修改">
              {p.members.length === 0 ? <Empty>还没有成员。管理员不用加入也能看到。</Empty> : p.members.map((m) => (
                <div className="item" key={m.user}><b>{m.user}</b><span className="row small muted">{m.role && ROLE_LABEL[m.role]}{m.fromGroup && <span className="tag">来自用户组</span>}</span></div>
              ))}
            </Panel>
            {open === 'edit' && <ProjectDialog name={name} onClose={() => setOpen(undefined)} />}
            {open === 'move' && <MoveDialog name={name} onClose={() => setOpen(undefined)} />}
          </>
        )
      }}
    </Load>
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
    ['apiKeys', 'API 密钥', others(keys?.filter((k) => !k.revoked)).map((k) => [k.id, k.name, k.project] as const)],
  ] as const
  const [chosen, setChosen] = useState<Record<(typeof groups)[number][0], string[]>>({ deployments: [], services: [], secrets: [], voices: [], apiKeys: [] })
  const total = Object.values(chosen).reduce((n, list) => n + list.length, 0)
  const move = async () => {
    const ok = await act(() => api('post', '/projects/{name}/move', { path: { name }, body: chosen }), `已移入 ${total} 个对象`)
    if (ok) onClose()
  }
  return (
    <Modal title={`把对象移入 ${name}`} onClose={onClose}>
      <p className="hint">服务和它的部署、部署和它的凭据必须在同一个项目里，所以要一起选。音色限定了服务时也一样。移动不重启副本；历史事件和用量会跟着移过来。</p>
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
