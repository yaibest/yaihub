// SPDX-License-Identifier: Apache-2.0
import { Plus } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { api, upload } from '../api/client.ts'
import { useSecrets } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Secret, SecretType } from '../api/types.ts'
import { badPair, compact, fromLines, toLines } from '../lib/text.ts'
import { useCan } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { Ago, Btn, Load, MenuItem, Note, PageHead, RowMenu, Tabs } from '../ui/basic.tsx'
import { Check, Field, Input, Select, Textarea, Toolbar } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { EnvSettingsForm, fromEnvForm, SecretSelect, toEnvForm } from '../ui/EnvSettingsForm.tsx'
import { ProjectField, ProjectFilter, useDefaultProject, useProjectScope } from '../ui/project.tsx'
import { ENABLED, NOTE, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'
import { BackupTab } from './SettingsBackup.tsx'
import { DeliveryTab } from './SettingsDelivery.tsx'
import { ExternalTab } from './SettingsExternal.tsx'
import { GlobalSettingsForm, saveSettings as save, TestButton, type TabProps } from './settingsTab.tsx'
import { FormPage, FormSection } from '../ui/form-page.tsx'

const TABS = [['platform', '平台'], ['environment', '环境配置'], ['secrets', '凭据'], ['external', '外部来源'], ['delivery', '通知与外送'], ['backup', '备份']] as const
/** 以前的地址，收藏过的链接还能用。 */
const MOVED: Record<string, string> = { appearance: href('settings', 'platform'), channels: href('settings', 'delivery'), logs: href('settings', 'delivery'), identity: href('users', 'identity') }

export function SettingsPage({ tab }: { tab: string }) {
  const admin = useCan('settings.write')
  const moved = MOVED[tab]
  useEffect(() => {
    if (moved) location.replace(moved)
  }, [moved])
  return (
    <>
      <PageHead title="系统设置" sub={admin ? '对整个平台生效。' : '对整个平台生效，只有管理员能修改。'} tabs={<Tabs current={tab} items={TABS.map(([key, text]) => [key, text, href('settings', key)])} />} />
      {tab === 'platform' && <GlobalSettingsForm key={tab} view={Platform} />}
      {tab === 'environment' && <GlobalSettingsForm key={tab} view={Environment} />}
      {tab === 'secrets' && <Secrets />}
      {tab === 'external' && <ExternalTab />}
      {tab === 'delivery' && <GlobalSettingsForm key={tab} view={DeliveryTab} />}
      {tab === 'backup' && <GlobalSettingsForm key={tab} view={BackupTab} />}
    </>
  )
}

function Platform({ current, reload }: TabProps) {
  const [base] = useState(current)
  const allowed = useCan('settings.write')
  const [f, setF] = useState({
    gatewayAddress: base.gatewayAddress ?? '',
    gatewaySources: fromLines(base.gatewaySources),
    mediaDomains: fromLines(base.mediaDomains),
    timeZone: base.timeZone ?? '',
    currency: base.currency ?? '',
    migrateAfterSeconds: String(base.migrateAfterSeconds ?? ''),
    maxParallelDownloads: String(base.maxParallelDownloads ?? ''),
    auditRetentionDays: String(base.auditRetentionDays ?? ''),
    shapeRetentionDays: String(base.shapeRetentionDays ?? ''),
    sharedMemoryPercent: String(base.sharedMemoryPercent ?? ''),
    reservationMinutes: String(base.reservationMinutes ?? ''),
    capacitySafetyPercent: String(base.capacitySafetyPercent ?? ''),
    slowFirstTokenSeconds: String(base.slowFirstTokenSeconds ?? ''),
    slowRequestSeconds: String(base.slowRequestSeconds ?? ''),
    catalogUrl: base.catalogUrl ?? '',
    catalogPublicKey: base.catalogPublicKey ?? '',
    recipes: !base.recipesOff,
    recipesUrl: base.recipesUrl ?? '',
    accessLog: base.accessLog ?? false,
    tracingAddress: base.tracing?.address ?? '',
    tracingSecret: base.tracing?.headerSecret ?? '',
    tracingPercent: String(base.tracing?.address ? (base.tracing.percent ?? 0) : 10),
  })
  const secrets = useSecrets().data ?? []
  const [opened] = useState(() => JSON.stringify(f))
  const input = (label: string, key: Exclude<keyof typeof f, 'recipes' | 'accessLog'>, placeholder: string, type = 'text', hint?: string) => (
    <Field label={label} hint={hint}><Input type={type} min={type === 'number' ? 0 : undefined} step={key.startsWith('slow') || key === 'tracingPercent' ? 'any' : undefined} disabled={!allowed} placeholder={placeholder} value={f[key]} onChange={(e) => setF({ ...f, [key]: e.target.value })} /></Field>
  )
  const int = (value: string) => (value.trim() === '' ? undefined : Math.max(0, Math.floor(Number(value))))
  const traced = Boolean(f.tracingAddress.trim())
  const problem = f.catalogUrl.trim() && !f.catalogPublicKey.trim()
    ? '填了远程目录的地址，就要一起填签名公钥。'
    : traced && !/^https?:\/\/\S+$/.test(f.tracingAddress.trim())
      ? '追踪收集器的地址要以 http:// 或 https:// 开头。'
      : traced && !(f.tracingPercent.trim() && Number(f.tracingPercent) >= 0 && Number(f.tracingPercent) <= 100)
        ? '抽多少来记要填 0–100。'
        : undefined
  const submit = () => save(base, {
    gatewayAddress: f.gatewayAddress.trim() || undefined,
    gatewaySources: toLines(f.gatewaySources),
    mediaDomains: toLines(f.mediaDomains),
    timeZone: f.timeZone.trim() || undefined,
    currency: f.currency.trim() || undefined,
    migrateAfterSeconds: int(f.migrateAfterSeconds),
    maxParallelDownloads: int(f.maxParallelDownloads),
    auditRetentionDays: int(f.auditRetentionDays),
    shapeRetentionDays: int(f.shapeRetentionDays),
    sharedMemoryPercent: int(f.sharedMemoryPercent),
    reservationMinutes: int(f.reservationMinutes),
    capacitySafetyPercent: int(f.capacitySafetyPercent),
    slowFirstTokenSeconds: Number(f.slowFirstTokenSeconds) || undefined,
    slowRequestSeconds: Number(f.slowRequestSeconds) || undefined,
    catalogUrl: f.catalogUrl.trim() || undefined,
    catalogPublicKey: f.catalogPublicKey.trim() || undefined,
    recipesOff: !f.recipes || undefined,
    recipesUrl: f.recipesUrl.trim() || undefined,
    accessLog: f.accessLog || undefined,
    tracing: traced ? compact({ address: f.tracingAddress.trim(), headerSecret: f.tracingSecret, percent: Number(f.tracingPercent) || undefined }) : undefined,
  }, reload)
  return (
    <FormPage dirty={JSON.stringify(f) !== opened} problem={problem} need="settings.write" onSave={submit} onReset={reload}>
      <FormSection title="网关" note="调用方从哪里访问，副本端口对谁开放。">
        {input('调用方访问网关的地址', 'gatewayAddress', 'https://ai.example.corp:8000', 'text', '用在示例代码里。')}
        <Field label="额外允许访问副本端口的来源（每行一个）" hint="节点防火墙默认只放行网关。"><Textarea disabled={!allowed} value={f.gatewaySources} placeholder="10.0.9.0/24" onChange={(e) => setF({ ...f, gatewaySources: e.target.value })} /></Field>
        <Field label="允许请求里的图片、视频、音频来自哪些域名（每行一个）" hint="留空时，调用方要把文件转成 base64 放进请求。填了以后，引擎会去这些域名下载，请只填信任的。"><Textarea disabled={!allowed} value={f.mediaDomains} placeholder="img.example.com" onChange={(e) => setF({ ...f, mediaDomains: e.target.value })} /></Field>
        <Gateways />
      </FormSection>
      <FormSection title="额度与用量" note="额度在项目、成员和密钥上分别定，单价在服务上定。">
        <Field label="时区" hint="额度的一天和一个月、用量按天汇总，都从这个时区的零点开始；自动扩缩的时间表也按它算。改了以后，这个月已经用掉的会按新的重新算。">
          <Input list="time-zones" autoComplete="off" disabled={!allowed} placeholder="Asia/Shanghai" value={f.timeZone} onChange={(e) => setF({ ...f, timeZone: e.target.value })} />
        </Field>
        <datalist id="time-zones">{Intl.supportedValuesOf('timeZone').map((z) => <option key={z} value={z} />)}</datalist>
        {input('货币', 'currency', '元', 'text', '写在单价和成本后面，最长 8 个字。只是一个标签，改了不会换算以前的数字。')}
      </FormSection>
      <FormSection title="故障与下载" note="留空时使用输入框里灰色的默认值，下同。">
        <div className="grid2">
          {input('节点失联多久后迁移（秒）', 'migrateAfterSeconds', '120', 'number')}
          {input('同一模型同时下载的节点数', 'maxParallelDownloads', '2', 'number')}
        </div>
      </FormSection>
      <FormSection title="调度与容量">
        <div className="grid2">
          {input('一张卡上显存预算之和的上限（%）', 'sharedMemoryPercent', '95', 'number', '用于共享一张卡的副本。')}
          {input('为等待中的副本预留加速卡多久（分钟）', 'reservationMinutes', '30', 'number', '防止小副本一直插队，让大副本等不到卡。')}
          {input('扩容建议按安全容量的百分之几计算', 'capacitySafetyPercent', '80', 'number')}
        </div>
      </FormSection>
      <FormSection title="请求记录" note="失败的都记；下面两个数决定什么算慢。每把密钥每分钟最多记 100 个失败的、100 个慢的。">
        <div className="grid2">
          {input('流式请求：首 token 超过多少秒', 'slowFirstTokenSeconds', '5', 'number')}
          {input('非流式请求：总时间超过多少秒', 'slowRequestSeconds', '60', 'number')}
        </div>
      </FormSection>
      <FormSection title="访问日志和追踪" note="交给公司自己的日志系统和追踪系统。都没有提示词和回答，也不用重启网关。">
        <Check checked={f.accessLog} disabled={!allowed} onChange={(accessLog) => setF({ ...f, accessLog })}>网关把全部请求写到标准输出</Check>
        <p className="hint">每个请求一行 JSON，内容和请求记录一样。</p>
        {input('追踪收集器的地址（留空为关闭）', 'tracingAddress', 'http://otel.example.corp:4318', 'text', 'OpenTelemetry 收集器的 HTTP 端口，一般是 4318。追踪由网关发出，网关所在的机器要能访问它。')}
        {traced && (
          <>
            <div className="grid2">
              {input('抽多少来记（%）', 'tracingPercent', '10', 'number', '调用方自己带了 traceparent 的，跟着它的决定。0 表示只记调用方带来的。')}
              <SecretSelect label="Authorization 头的凭据" disabled={!allowed} value={f.tracingSecret} type={['token', 'opaque']} secrets={secrets} onChange={(tracingSecret) => setF({ ...f, tracingSecret })} />
            </div>
            <div className="mt"><TestButton target="tracing" dirty={JSON.stringify(f) !== opened} label="检查能否连上" /></div>
          </>
        )}
      </FormSection>
      <FormSection title="数据保留">
        <div className="grid2">
          {input('审计日志（天）', 'auditRetentionDays', '200', 'number')}
          {input('流量形状（天）', 'shapeRetentionDays', '7', 'number')}
        </div>
      </FormSection>
      <FormSection title="远程目录" note="不升级平台，也能得到新的引擎版本、模型配方、诊断规则和压测工具。">
        {input('地址（留空为关闭）', 'catalogUrl', 'https://…', 'text', '每天检查一次，有新内容时在引擎页提示；确认后才生效。')}
        {input('签名公钥（Ed25519，base64）', 'catalogPublicKey', '', 'text', '用来核对目录是谁发布的。没有外网、只用文件更新时，也要填。')}
      </FormSection>
      <FormSection title="引擎官方配方" note="引擎官方为每个模型写的启动命令。推荐配置优先用它，不用在这里逐个填。">
        <Check checked={f.recipes} disabled={!allowed} onChange={(recipes) => setF({ ...f, recipes })}>每天自动更新</Check>
        {input('从哪里更新', 'recipesUrl', 'https://recipes.vllm.ai', 'text', '控制面不能访问外网时，填内网镜像的地址，或关掉自动更新，改用文件导入。文件在能上外网的机器上用 yaihub catalog download 生成。')}
        <RecipeStatus />
      </FormSection>
    </FormPage>
  )
}

/** 连着的网关，和断开了但还替它留着一份的。只有断开的能移除。 */
function Gateways() {
  const items = useQuery('gateways', () => api('get', '/gateways'), 10_000).data ?? []
  const remove = async (id: string) => {
    const ok = await confirmDialog({
      title: `移除网关 ${id}？`,
      body: <p>确定它不会再回来，才移除。移除后，替它留着的限流和额度都归别的网关用；它要是其实还在服务，加起来就会超。</p>,
      confirm: '移除',
      danger: true,
    })
    if (ok) await act(() => api('delete', '/gateways/{id}', { path: { id } }), '已移除')
  }
  if (items.length === 0) return null
  return (
    <div className="mt" role="group" aria-label="网关列表">
      {items.map((g) => (
        <div className="item" key={g.id}>
          <span className="row min-w-0 flex-1"><b className="mono small">{g.id}</b><Status info={g.online ? { ...ENABLED, text: '在线' } : { ...WARN, text: '断开了' }} />{g.pool && <span className="tag">资源池 {g.pool}</span>}<span className="small muted">{g.online ? g.version : <><Ago at={g.awaySince} />断开。它可能还在服务，限流和额度都替它留着一份</>}</span></span>
          {!g.online && <Btn small need="settings.write" onClick={() => remove(g.id)}>移除</Btn>}
        </div>
      ))}
    </div>
  )
}

/** 官方配方现在是哪天的、有没有更新成。按已保存的设置更新，和上面没保存的修改无关。 */
function RecipeStatus() {
  const { data: r } = useQuery('recipes/upstream', () => api('get', '/recipes/upstream'))
  const picker = useRef<HTMLInputElement>(null)
  if (!r) return null
  return (
    <>
      <div className="row mt">
        <span>
          现有 {r.count} 份，{r.snapshot || !r.updatedAt ? '是安装包自带的，还没有联网更新过' : <><Ago at={r.updatedAt} />更新{r.changed ? `，那次有 ${r.changed} 份新的或改过的` : ''}</>}
        </span>
        <span className="space" />
        <Btn small need="settings.write" onClick={() => picker.current?.click()}>从文件导入</Btn>
        <input ref={picker} type="file" accept=".gz" hidden aria-label="官方配方文件" onChange={async (e) => { const file = e.target.files?.[0]; e.target.value = ''; if (file) await act(async () => upload('/recipes/upstream/import', await file.arrayBuffer()), '官方配方已更新') }} />
        <Btn small need="engine.write" disabled={!r.enabled || r.refreshing} onClick={() => act(() => api('post', '/recipes/upstream/refresh'), '已开始更新')}>{r.refreshing ? '正在更新…' : '立即更新'}</Btn>
      </div>
      {r.problem && <Note status={WARN}>最近一次更新：{r.problem}</Note>}
    </>
  )
}

function Environment({ current, reload }: TabProps) {
  const [base] = useState(current)
  const allowed = useCan('settings.write')
  const secrets = useSecrets().data ?? []
  const [form, setForm] = useState(() => toEnvForm(base.env))
  const bad = badPair(form.env) ?? badPair(form.rewrites)
  const [opened] = useState(() => JSON.stringify(form))
  return (
    <FormPage dirty={JSON.stringify(form) !== opened} problem={bad && `“${bad}”应写成“键=值”。`} need="settings.write" onSave={() => save(base, { env: fromEnvForm(form) }, reload)} onReset={reload}>
      <EnvSettingsForm level="global" form={form} onChange={setForm} secrets={secrets} disabled={!allowed} />
    </FormPage>
  )
}

const SECRET_TYPES: Record<SecretType, string> = { token: '访问令牌', registry: '镜像仓库', ca: 'CA 证书', opaque: '其他' }

function Secrets() {
  const query = useSecrets()
  const { many, filter } = useProjectScope()
  const [editing, setEditing] = useState<Secret | 'new'>()
  const remove = async (s: Secret) => {
    const ok = await confirmDialog({ title: `删除凭据 ${s.name}？`, body: <p>引用它的设置和部署，下次用到时会失败。</p>, confirm: '删除', danger: true })
    if (ok) await act(() => api('delete', '/secrets/{name}', { path: { name: s.name } }), '已删除')
  }
  return (
    <>
      <Toolbar>
        <p className="text-muted-foreground">加密保存，按名字引用。值只能写入，不能再读出来。</p>
        <span className="space" /><ProjectFilter /><Btn icon={Plus} need="secret.write" onClick={() => setEditing('new')}>新建凭据</Btn>
      </Toolbar>
      <Load query={query}>
        {(items) => (
          <ListTable items={filter(items)} unit="个凭据" empty="还没有凭据" head={<tr><th>名字</th>{many && <th>项目</th>}<th>类型</th><th>用于</th><th>更新</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(s) => (
              <tr key={s.name}>
                <td className="strong mono small">{s.name}</td>{many && <td className="small">{s.project}</td>}<td><span className="tag">{SECRET_TYPES[s.type]}</span></td>
                <td className="small muted">{[s.username, s.registry].filter(Boolean).join(' @ ') || '—'}</td>
                <td className="small muted"><Ago at={s.updatedAt ?? s.createdAt} /></td>
                <td className="actions"><RowMenu name={s.name}><MenuItem need="secret.write" onClick={() => setEditing(s)}>轮换</MenuItem><MenuItem danger need="secret.write" onClick={() => remove(s)}>删除</MenuItem></RowMenu></td>
              </tr>
            )}
          </ListTable>
        )}
      </Load>
      {editing && <SecretDialog current={editing === 'new' ? undefined : editing} taken={(query.data ?? []).map((s) => s.name)} onClose={() => setEditing(undefined)} />}
    </>
  )
}

function SecretDialog({ current, taken, onClose }: { current?: Secret; taken: readonly string[]; onClose: () => void }) {
  const [name, setName] = useState(current?.name ?? '')
  const [type, setType] = useState<SecretType>(current?.type ?? 'token')
  const [value, setValue] = useState('')
  const [registry, setRegistry] = useState(current?.registry ?? '')
  const [username, setUsername] = useState(current?.username ?? '')
  const fallback = useDefaultProject()
  const [picked, setProject] = useState(current?.project)
  const project = picked ?? fallback
  // PUT 同时用于新建和轮换，新建时重名会覆盖已有的，所以要拦住
  const exists = !current && taken.includes(name.trim())
  const submit = async () => {
    const ok = await act(
      () => api('put', '/secrets/{name}', { path: { name: name.trim() }, body: { type, value, project: project || undefined, ...(type === 'registry' ? { registry: registry.trim(), username: username.trim() } : {}) } }),
      current ? '已轮换' : '已保存',
    )
    if (ok) onClose()
  }
  return (
    <Modal title={current ? `轮换 ${current.name}` : '新建凭据'} size="sm" onClose={onClose}>
      <Field label="名字"><Input value={name} disabled={Boolean(current)} autoComplete="off" placeholder="hf-token" onChange={(e) => setName(e.target.value)} /></Field>
      <ProjectField value={project} onChange={setProject} fixed={Boolean(current)} />
      {exists && <Note status={WARN}>已经有这个名字了。要换值请用“轮换”。</Note>}
      <Field label="类型"><Select value={type} disabled={Boolean(current)} onChange={(e) => setType(e.target.value as SecretType)}>{(Object.keys(SECRET_TYPES) as SecretType[]).map((t) => <option key={t} value={t}>{SECRET_TYPES[t]}</option>)}</Select></Field>
      {type === 'registry' && (
        <>
          <Field label="镜像仓库地址"><Input value={registry} placeholder="harbor.corp" onChange={(e) => setRegistry(e.target.value)} /></Field>
          <Field label="用户名"><Input value={username} autoComplete="off" onChange={(e) => setUsername(e.target.value)} /></Field>
        </>
      )}
      <Field label={type === 'registry' ? '密码' : type === 'ca' ? '证书（PEM）' : '值'}>
        {type === 'ca' ? <Textarea value={value} onChange={(e) => setValue(e.target.value)} placeholder="-----BEGIN CERTIFICATE-----" /> : <Input type="password" autoComplete="new-password" value={value} onChange={(e) => setValue(e.target.value)} />}
      </Field>
      <Note status={NOTE}>保存后只能覆盖，不能查看。</Note>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="secret.write" disabled={!name.trim() || !value || exists || (type === 'registry' && !registry.trim())} onClick={submit}>{current ? '轮换' : '保存'}</Btn></ModalFoot>
    </Modal>
  )
}
