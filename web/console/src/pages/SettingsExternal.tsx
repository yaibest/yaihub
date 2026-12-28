// SPDX-License-Identifier: Apache-2.0
// 设置：外部来源。别人的模型服务，放行了的项目才能把请求发过去。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useCurrency, useExternals, useProjects, useSecrets } from '../api/hooks.ts'
import { refreshAll } from '../api/query.ts'
import type { ExternalProvider } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { axis, money } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { fromPriceForm, toPriceForm, type PriceForm } from '../lib/price.ts'
import { href } from '../lib/router.ts'
import { fromLines, toLines } from '../lib/text.ts'
import { Btn, Load, MenuItem, Note, RowMenu } from '../ui/basic.tsx'
import { act, confirmDialog, Drawer, ModalFoot } from '../ui/dialog.tsx'
import { SecretSelect } from '../ui/EnvSettingsForm.tsx'
import { Check, Field, FieldGroup, Input, Select, Textarea, Toolbar } from '../ui/form.tsx'
import { QuotaUse } from '../ui/quota.tsx'
import { EXTERNAL_STATUS, Status, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

const FORMATS: Record<ExternalProvider['spec']['format'], string> = { openai: 'OpenAI', anthropic: 'Anthropic' }

export function ExternalTab() {
  const query = useExternals()
  const [editing, setEditing] = useState<ExternalProvider | 'new'>()
  const remove = async (p: ExternalProvider) => {
    const ok = await confirmDialog({
      title: `删除外部来源 ${p.name}？`,
      body: p.services.length ? <p>服务 {p.services.join('、')} 还在用它，要先从服务里去掉。只想马上停掉，编辑它，把放行的项目都去掉。</p> : <p>没有服务在用它。凭据不会一起删。</p>,
      confirm: '删除',
      danger: true,
    })
    if (ok) await act(() => api('delete', '/external-providers/{name}', { path: { name: p.name } }), '已删除')
  }
  return (
    <>
      <Toolbar>
        <p className="text-muted-foreground">别人的模型服务，可以放进服务的分流或备用目标。服务和密钥所在的项目都放行了，请求才会发出去。</p>
        <span className="space" /><Btn icon={Plus} need="settings.write" onClick={() => setEditing('new')}>新建外部来源</Btn>
      </Toolbar>
      <Load query={query}>
        {(items) => (
          <ListTable items={items} unit="个外部来源" empty="还没有外部来源，请求都由自己的部署处理" head={<tr><th>名字</th><th>能用的模型</th><th>放行的项目</th><th>用着它的服务</th><th>这个月用了</th><th>状态</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(p) => (
              <tr key={p.name}>
                <td><b className="strong mono small">{p.name}</b><div className="small muted break-all">{p.spec.baseUrl}</div></td>
                <td className="small">{p.spec.models.slice(0, 3).join('、')}{p.spec.models.length > 3 && ` 等 ${p.spec.models.length} 个`}<div className="muted">{FORMATS[p.spec.format]} 格式</div></td>
                <td className="small">{p.spec.projects?.length ? p.spec.projects.join('、') : <span className="muted">没有放行，不会发</span>}</td>
                <td className="small">{p.services.length ? p.services.map((s, i) => <span key={s} className="nowrap">{i > 0 && '、'}<a href={`${href('services')}?q=${encodeURIComponent(s)}`}>{s}</a></span>) : <span className="muted">没有</span>}</td>
                <td><Used provider={p} /></td>
                <td><Status info={EXTERNAL_STATUS[p.state]} />{p.state === 'failing' && <div className="small muted">下一个请求成功后恢复</div>}</td>
                <td className="actions"><RowMenu name={p.name}><MenuItem need="settings.write" onClick={() => setEditing(p)}>编辑</MenuItem><MenuItem danger need="settings.write" onClick={() => remove(p)}>删除</MenuItem></RowMenu></td>
              </tr>
            )}
          </ListTable>
        )}
      </Load>
      {editing && <Editor current={editing === 'new' ? undefined : editing} taken={(query.data ?? []).map((p) => p.name)} onClose={() => setEditing(undefined)} />}
    </>
  )
}

function Used({ provider: { name, spec, used } }: { provider: ExternalProvider }) {
  const currency = useCurrency()
  const limit = spec.monthlyLimit
  if (limit?.tokens || limit?.requests || limit?.cost) return <QuotaUse quota={{ period: 'month', ...limit }} used={used} label={name} />
  return <span className="small">{axis(used.requests ?? 0)} 个请求，{axis(used.tokens ?? 0)} token{used.cost ? `，成本 ${money(used.cost)} ${currency}` : ''}<div className="muted">没有上限</div></span>
}

const EMPTY_PRICE = toPriceForm(undefined)
const amount = (text: string) => Math.max(0, Number(text) || 0) || undefined

function Editor({ current, taken, onClose }: { current?: ExternalProvider; taken: readonly string[]; onClose: () => void }) {
  const allowed = useCan('settings.write')
  const secrets = useSecrets().data ?? []
  const projects = useProjects().data ?? []
  const currency = useCurrency()
  const spec = current?.spec
  const [f, setF] = useState({
    name: current?.name ?? '',
    baseUrl: spec?.baseUrl ?? '',
    format: spec?.format ?? 'openai',
    secret: spec?.secret ?? '',
    models: fromLines(spec?.models),
    projects: spec?.projects ?? [],
    tokens: String(spec?.monthlyLimit?.tokens || ''),
    requests: String(spec?.monthlyLimit?.requests || ''),
    cost: String(spec?.monthlyLimit?.cost || ''),
  })
  const [prices, setPrices] = useState<Record<string, PriceForm>>(() => Object.fromEntries(Object.entries(spec?.prices ?? {}).map(([m, p]) => [m, toPriceForm(p)])))
  const set = (patch: Partial<typeof f>) => setF({ ...f, ...patch })
  const models = [...new Set(toLines(f.models))]
  const problem = !NAME_RULE.test(f.name) ? '名字只能用小写字母、数字和 -。'
    : !current && taken.includes(f.name) ? '已经有这个名字了。'
      : !/^https:\/\/[^\s/?#]+/.test(f.baseUrl.trim()) ? '地址要以 https:// 开头。'
        : !f.secret ? '要选一个放密钥的凭据。'
          : models.length === 0 ? '要写明能用哪些模型。' : undefined
  const input = (key: 'tokens' | 'requests' | 'cost', label: string) => (
    <Field label={label} hint={key === 'cost' ? '没填单价的模型不算。' : Number(f[key]) >= 10_000 ? `也就是 ${axis(Number(f[key]))}` : undefined}>
      <Input type="number" min={0} step={key === 'cost' ? 'any' : 1} disabled={!allowed} placeholder="不限" value={f[key]} onChange={(e) => set({ [key]: e.target.value })} />
    </Field>
  )
  const save = async () => {
    const priced = models.flatMap((m) => {
      const p = prices[m] && fromPriceForm(prices[m])
      return p ? [[m, p] as const] : []
    })
    const body = {
      name: f.name,
      version: current?.version,
      spec: {
        baseUrl: f.baseUrl.trim(), format: f.format, secret: f.secret, models, projects: f.projects,
        monthlyLimit: { tokens: amount(f.tokens), requests: amount(f.requests), cost: amount(f.cost) },
        prices: priced.length ? Object.fromEntries(priced) : undefined,
      },
    }
    const ok = await act(
      () => current ? api('put', '/external-providers/{name}', { path: { name: current.name }, body }) : api('post', '/external-providers', { body }),
      current ? '已保存，几秒内生效' : `已新建外部来源 ${f.name}`,
      () => { refreshAll(); onClose() },
    )
    if (ok) onClose()
  }
  return (
    <Drawer title={current ? `编辑外部来源 ${current.name}` : '新建外部来源'} onClose={onClose}>
      <Field label="名字"><Input disabled={!allowed || Boolean(current)} value={f.name} placeholder="dashscope" onChange={(e) => set({ name: e.target.value })} /></Field>
      <Field label="接口地址" hint={<>只支持 https，对方文档里叫 base URL。要经过代理才能访问的，在<a href={href('settings', 'environment')}>环境配置</a>里填 HTTPS 代理。</>}><Input disabled={!allowed} value={f.baseUrl} placeholder="https://dashscope.aliyuncs.com/compatible-mode/v1" onChange={(e) => set({ baseUrl: e.target.value })} /></Field>
      <Field label="接口格式" hint={f.format === 'anthropic' ? '只能用 Messages 接口。平台只转发，不转换格式。' : '能用对话、补全、向量和 Responses 接口。平台只转发，不转换格式。'}>
        <Select disabled={!allowed} value={f.format} onChange={(e) => set({ format: e.target.value as typeof f.format })}>{(Object.keys(FORMATS) as (keyof typeof FORMATS)[]).map((k) => <option key={k} value={k}>{FORMATS[k]}</option>)}</Select>
      </Field>
      <SecretSelect label="放密钥的凭据" empty="请选择" disabled={!allowed} value={f.secret} type={['token', 'opaque']} secrets={secrets} onChange={(secret) => set({ secret })} />
      <p className="hint">把对方给的密钥存成“访问令牌”类型的<a href={href('settings', 'secrets')}>凭据</a>，再在这里选。</p>
      <Field label="能用的模型（每行一个）" hint="写对方那边的模型名。不在这里的用不了。"><Textarea disabled={!allowed} value={f.models} placeholder="qwen4-max" onChange={(e) => set({ models: e.target.value })} /></Field>
      <FieldGroup label="放行的项目">
        {projects.map((p) => <Check key={p.name} disabled={!allowed} checked={f.projects.includes(p.name)} onChange={(on) => set({ projects: on ? [...f.projects, p.name] : f.projects.filter((x) => x !== p.name) })}>{p.name}</Check>)}
        {f.projects.length > 0
          ? <Note status={WARN}>这些项目的服务可以把请求内容发到公司外面。去掉以后马上不再发。</Note>
          : <p className="hint">一个都不选时，请求不会发出去。</p>}
      </FieldGroup>
      <h3 className="subhead">一个月最多用多少</h3>
      <p className="hint">用完就不再发，到下个月恢复。空着就是不限。</p>
      <div className="grid2">{input('tokens', 'token')}{input('requests', '请求')}{input('cost', `成本（${currency}）`)}</div>
      {models.length > 0 && (
        <details className="mt" open={Object.keys(prices).length > 0}><summary>单价</summary>
          <p className="hint">用来算内部成本，每百万 token 多少{currency}。没填的，用服务的单价。</p>
          {models.map((m) => {
            const p = prices[m] ?? EMPTY_PRICE
            const price = (key: 'input' | 'cachedInput' | 'output', label: string, placeholder = '不算') => (
              <Field label={label}><Input type="number" min={0} max={100_000} step="any" disabled={!allowed} aria-label={`${m} 的${label}单价`} placeholder={placeholder} value={p[key]} onChange={(e) => setPrices({ ...prices, [m]: { ...p, [key]: e.target.value } })} /></Field>
            )
            return (
              <div key={m} role="group" aria-label={`${m} 的单价`} className="border-b py-3">
                <b className="mono small">{m}</b>
                <div className="grid grid-cols-3 gap-3">{price('input', '输入')}{price('cachedInput', '缓存命中', p.input || '和输入一样')}{price('output', '输出')}</div>
              </div>
            )
          })}
        </details>
      )}
      <ModalFoot>
        {problem && <span className="mr-auto self-center text-[13px] text-muted-foreground">{problem}</span>}
        <Btn kind="ghost" onClick={onClose}>取消</Btn>
        <Btn kind="primary" need="settings.write" disabled={Boolean(problem)} onClick={save}>{current ? '保存' : '新建'}</Btn>
      </ModalFoot>
    </Drawer>
  )
}
