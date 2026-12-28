// SPDX-License-Identifier: Apache-2.0
// 模型广场：搜索上游的模型仓库，标明现有机器放不放得下，直接部署。
import { ArrowLeft, ArrowRight, Rocket, SearchIcon, Settings2, SquareTerminal, Star, X } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import { api } from '../api/client.ts'
import { useModels } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { HubFit, HubModel } from '../api/types.ts'
import { bytes, kindLabel, num, sourceLabel } from '../lib/format.ts'
import { commandHref, deployHref, isCommand, parseModel } from '../lib/hub.ts'
import { go, href, setQuery, useRoute } from '../lib/router.ts'
import { useStarred } from '../lib/starred.ts'
import { useDebounced } from '../lib/useDebounced.ts'
import { Ago, Btn, Callout, Empty, LinkBtn, Load, Note, PageHead, Panel, Segmented, Tabs, Tag } from '../ui/basic.tsx'
import { Check, Input, Select, Toolbar } from '../ui/form.tsx'
import { ImportCommand } from '../ui/ImportCommand.tsx'
import { NOTE, OK, Status, WARN } from '../ui/status.tsx'

export const ModelTabs = ({ current }: { current: 'hub' | 'models' }) => (
  <Tabs current={current} items={[['hub', '模型广场', href('hub')], ['models', '已缓存', href('models')]]} />
)

const TYPES = ['chat', 'embedding', 'rerank', 'asr', 'tts', 'image'] as const
type Source = 'modelscope' | 'huggingface'
type Sort = 'downloads' | 'updated'

const fitStatus = (fit: HubFit) => ({ ...(fit.state === 'card' ? OK : fit.state === 'none' ? WARN : NOTE), text: fit.text })

export function HubPage() {
  const { query } = useRoute()
  const source: Source = query.get('source') === 'huggingface' ? 'huggingface' : 'modelscope'
  const settled = useDebounced(query.get('q') ?? '')
  const q = settled.trim()
  // 平台能部署的只有这几类；没搜索时先看对话模型，免得满屏是只给画图软件用的模型
  const picked = query.get('type')
  const type = TYPES.find((t) => t === picked) ?? (picked === 'all' || q ? undefined : 'chat')
  const owner = useDebounced(query.get('owner') ?? '').trim()
  const sort = (['downloads', 'updated'] as const).find((s) => s === query.get('sort'))
  const page = Math.max(1, Math.trunc(Number(query.get('page'))) || 1)
  const onlyFit = query.get('fit') === '1'
  const starred = useStarred()
  const [importing, setImporting] = useState(false)
  const direct = parseModel(query.get('q') ?? '', source)
  // 粘贴的网页地址和绝对路径不用拿去搜索
  const searching = !isCommand(q) && !(direct && (direct.source === 'local' || /:\/\/|\.\w+\/.+\//.test(q)))
  const results = useQuery(
    searching ? `hub/${JSON.stringify([source, q, type, owner, sort, page])}` : null,
    () => api('get', '/hub/models', { query: { source, q: q || undefined, type, owner: owner || undefined, sort, page } }),
    0,
  )
  const filter = (patch: Record<string, string | undefined>) => setQuery({ page: undefined, ...patch })
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (direct) go(deployHref(direct))
    else if (isCommand(q)) go(commandHref(q, source))
  }
  return (
    <>
      <PageHead title="选一个模型来部署" sub="搜索模型仓库，按现有机器剩余的显存标明放不放得下。也可以粘贴启动命令、模型网页的地址、仓库名，或节点上的绝对路径。" tabs={<ModelTabs current="hub" />}>
        <Btn icon={SquareTerminal} need="deployment.write" onClick={() => setImporting(true)}>从命令导入</Btn>
        <LinkBtn icon={Settings2} to={href('deploy-new')} need="deployment.write">自定义部署</LinkBtn>
      </PageHead>
      <form onSubmit={submit} className="flex shrink-0 gap-3">
        <Input aria-label="搜索或粘贴模型" placeholder="例如 Qwen3 8B，或 https://modelscope.cn/models/Qwen/Qwen3-8B" value={query.get('q') ?? ''} onChange={(e) => filter({ q: e.target.value })} onPaste={(e) => {
          // 命令通常有好几行，放进单行的输入框会粘在一起，而且可能带着密钥，不能写进地址
          const text = e.clipboardData.getData('text')
          if (!isCommand(text)) return
          e.preventDefault()
          go(commandHref(text, source))
        }} />
        {direct ? <Btn kind="primary" type="submit" icon={Rocket} need="deployment.write" onClick={() => go(deployHref(direct))}>部署这个模型</Btn> : <Btn type="submit" icon={SearchIcon}>搜索</Btn>}
      </form>
      <Toolbar>
        <Segmented<Source> label="来源" value={source} options={[['modelscope', 'ModelScope'], ['huggingface', 'Hugging Face']]} onChange={(v) => filter({ source: v === 'modelscope' ? undefined : v })} />
        <Select aria-label="类型" className="w-auto min-w-32" value={type ?? 'all'} onChange={(e) => filter({ type: e.target.value })}>
          <option value="all">全部类型</option>
          {TYPES.map((t) => <option key={t} value={t}>{kindLabel(t)}</option>)}
        </Select>
        <Select aria-label="排序" className="w-auto min-w-32" value={sort ?? 'default'} onChange={(e) => filter({ sort: e.target.value === 'default' ? undefined : (e.target.value as Sort) })}>
          <option value="default">{q ? '最相关' : '热门'}</option><option value="downloads">下载最多</option><option value="updated">最近更新</option>
        </Select>
        <Input aria-label="组织" className="w-44" placeholder="组织，例如 Qwen" value={query.get('owner') ?? ''} onChange={(e) => filter({ owner: e.target.value })} />
        {owner && <Btn small kind="ghost" icon={Star} aria-pressed={starred.has(source, owner)} onClick={() => starred.toggle(source, owner)}>{starred.has(source, owner) ? '取消收藏' : `收藏 ${owner}`}</Btn>}
        <span className="[&>.check]:mt-0"><Check checked={onlyFit} onChange={(on) => setQuery({ fit: on ? '1' : undefined })}>只看现在放得下的</Check></span>
      </Toolbar>
      <Cached q={q} />
      {!q && !owner && page === 1 && <Starred source={source} />}
      {direct && !searching && (
        <Callout title={`${sourceLabel(direct.source)}：${direct.id}`}>
          <p>按回车或点“部署这个模型”，查看按现有机器推荐的配置。</p>
        </Callout>
      )}
      {searching && (
        <Load query={results}>
          {({ items, total, more }) => {
            const shown = onlyFit ? items.filter((m) => m.fit.state === 'card' || m.fit.state === 'cards') : items
            return (
              <Panel flush title={sourceLabel(source)} note={total >= 0 ? `共 ${num(total)} 个模型` : undefined} actions={(
                <span className="row tight">
                  <span className="small muted">第 {page} 页{onlyFit && `，${items.length} 个里有 ${shown.length} 个放得下`}</span>
                  <Btn small kind="ghost" icon={ArrowLeft} disabled={page === 1} onClick={() => setQuery({ page: page > 2 ? String(page - 1) : undefined }, true)}>上一页</Btn>
                  <Btn small kind="ghost" icon={ArrowRight} disabled={!more} onClick={() => setQuery({ page: String(page + 1) }, true)}>下一页</Btn>
                </span>
              )}>
                {shown.length === 0 ? <Empty>{items.length ? '这一页没有放得下的模型，看看下一页' : '没有找到模型。可以换个词，或直接粘贴完整的仓库名'}</Empty> : <Results items={shown} />}
              </Panel>
            )
          }}
        </Load>
      )}
      {importing && <ImportCommand source={source} onClose={() => setImporting(false)} />}
    </>
  )
}

/** 收藏的组织最近更新的模型。 */
function Starred({ source }: { source: Source }) {
  const owners = useStarred().list(source)
  const query = useQuery(owners.length ? `hub-starred/${source}/${owners.join()}` : null, async () => {
    const pages = await Promise.allSettled(owners.map((owner) => api('get', '/hub/models', { query: { source, owner, sort: 'updated' } })))
    const items = pages.flatMap((p) => (p.status === 'fulfilled' ? p.value.items : [])).filter((m) => TYPES.some((t) => t === m.type))
    return {
      items: items.sort((a, b) => (b.updatedAt ?? '').localeCompare(a.updatedAt ?? '')).slice(0, 6),
      failed: owners.filter((_, i) => pages[i]?.status === 'rejected'),
    }
  }, 0)
  const starred = useStarred()
  if (owners.length === 0) return null
  return (
    <Panel flush title="收藏的组织" note="最近更新的模型" actions={(
      <span className="row tight">{owners.map((o) => (
        <Tag key={o}><button type="button" className="link" onClick={() => setQuery({ owner: o })}>{o}</button> <button type="button" aria-label={`取消收藏 ${o}`} onClick={() => starred.toggle(source, o)}><X className="size-3" /></button></Tag>
      ))}</span>
    )}>
      <Load query={query}>
        {({ items, failed }) => (
          <>
            {items.length ? <Results items={items} /> : <Empty>没有平台能部署的模型</Empty>}
            {failed.length > 0 && <Note status={WARN}>读不到 {failed.join('、')} 的模型，稍后再试。</Note>}
          </>
        )}
      </Load>
    </Panel>
  )
}

function Results({ items }: { items: readonly HubModel[] }) {
  return (
    <div className="data-table list-table">
      <table>
        <thead><tr><th>模型</th><th>类型</th><th className="num">大小</th><th className="num">下载</th><th>更新</th><th>放得下吗</th><th><span className="sr-only">操作</span></th></tr></thead>
        <tbody>
          {items.map((m) => (
            <tr key={m.id}>
              <td>
                <div className="entity wrap-anywhere">{m.id}</div>
                <div className="flex max-w-xl flex-wrap items-center gap-1.5 small muted">
                  {m.title && m.title !== m.id.split('/')[1] && <span>{m.title}</span>}
                  {m.vision && <Tag>能看图</Tag>}
                  {m.recipe && <Tag>有配方</Tag>}
                  {m.gated && <Tag>需要授权</Tag>}
                  {m.notice && <span title={m.notice}><Tag>可能不能直接部署</Tag></span>}
                  {m.license && <span>{m.license}</span>}
                </div>
              </td>
              <td className="nowrap">{m.type ? kindLabel(m.type) : <span className="muted">—</span>}</td>
              <td className="num">{m.sizeBytes ? bytes(m.sizeBytes) : '—'}{m.params ? <div className="small muted">{params(m.params)}</div> : null}</td>
              <td className="num">{num(m.downloads)}</td>
              <td className="small muted nowrap"><Ago at={m.updatedAt} /></td>
              <td><Status info={fitStatus(m.fit)} /></td>
              <td className="nowrap text-right"><LinkBtn small to={deployHref(m)} need="deployment.write">部署</LinkBtn></td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

const params = (n: number): string => (n >= 1e9 ? `${num(n / 1e9, 1)}B 参数` : `${num(n / 1e6)}M 参数`)

/** 已经在节点上的模型，不用下载。 */
function Cached({ q }: { q: string }) {
  const models = (useModels().data ?? []).filter((m) => m.caches.some((c) => c.state === 'complete') && m.name.toLowerCase().includes(q.toLowerCase()))
  const [all, setAll] = useState(false)
  if (models.length === 0) return null
  const shown = all ? models : models.slice(0, 3)
  return (
    <Panel title="已经在节点上" note="不用下载，启动更快" actions={models.length > shown.length ? <Btn small kind="ghost" onClick={() => setAll(true)}>全部 {models.length} 个</Btn> : undefined}>
      {shown.map((m) => (
        <div className="item" key={m.id}>
          <span><a className="entity" href={href('models', m.id)}>{m.name}</a> <span className="small muted">{sourceLabel(m.source)} · {bytes(m.sizeBytes)} · {m.caches.filter((c) => c.state === 'complete').map((c) => c.node).join('、')}</span></span>
          <LinkBtn small to={deployHref({ source: m.source, id: m.name, revision: m.revision })} need="deployment.write">部署</LinkBtn>
        </div>
      ))}
    </Panel>
  )
}
