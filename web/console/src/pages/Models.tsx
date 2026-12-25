// SPDX-License-Identifier: Apache-2.0
import { Plus, Rocket, Server, Upload } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, useModels, useNodes, useSecrets } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { CacheAction, CacheEntry, ModelVersion, Node } from '../api/types.ts'
import { bytes, duration, shortHash, sourceLabel } from '../lib/format.ts'
import { deployHref } from '../lib/hub.ts'
import { go, href } from '../lib/router.ts'
import { toLines } from '../lib/text.ts'
import { Ago, Btn, Callout, DeploymentName, Empty, LinkBtn, Load, Meter, Note, PageHead, Panel, Segmented } from '../ui/basic.tsx'
import { Check, Choices, Field, FieldGroup, Input, Search, Select, Textarea, Toolbar, useSearch } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { cacheStatus, OK, Status, StatusIcon, WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'
import { ModelTabs } from './Hub.tsx'

const ACTIVE = new Set<CacheEntry['state']>(['queued', 'downloading', 'verifying', 'failed'])

function Standby({ model }: { model: ModelVersion }) {
  if (!model.standbyWanted) return <span className="muted small">不需要</span>
  const ready = model.standbyReady ?? 0
  return <Status info={ready >= model.standbyWanted ? { ...OK, text: `满足 ${ready} / ${model.standbyWanted}` } : { ...WARN, text: `不足 ${ready} / ${model.standbyWanted}` }} />
}

export function CacheProgress({ cache }: { cache: CacheEntry }) {
  if (cache.state === 'downloading') {
    const done = cache.doneBytes ?? 0
    const total = cache.sizeBytes ?? 0
    const left = cache.bytesPerSecond && total ? duration((total - done) / cache.bytesPerSecond) : null
    return (
      <div>
        <div className="row tight"><Meter value={total ? done / total : 0} width={140} label="下载进度" /><span className="small num">{total ? `${Math.floor((done / total) * 100)}%` : '—'}</span></div>
        <div className="small muted">{bytes(done)} / {bytes(cache.sizeBytes)}{cache.bytesPerSecond ? ` · ${bytes(cache.bytesPerSecond)}/秒` : ''}{left && ` · 约剩 ${left}`}</div>
      </div>
    )
  }
  if (cache.message) return <span className="small muted">{cache.message}</span>
  if (cache.state === 'queued') return <span className="small muted">等前一个下载完成，避免同时占满出口带宽</span>
  if (cache.state === 'verifying') return <span className="small muted">正在计算 sha256</span>
  return <span className="small muted">{cache.verifiedAt ? <>完整，<Ago at={cache.verifiedAt} />校验过</> : '—'}</span>
}

/** 来源、仓库名和版本直接带过去，不用重填。 */
const modelDeployHref = (m: ModelVersion) => deployHref({ source: m.source, id: m.name, revision: m.revision })

export function ModelsPage() {
  const query = useModels()
  const [open, setOpen] = useState<'add' | 'import'>()
  const match = useSearch()
  return (
    <Load query={query}>
      {(items) => {
        const caches = items.flatMap((m) => m.caches.map((cache) => ({ model: m, cache })))
        const total = caches.reduce((sum, { model, cache }) => sum + (cache.state === 'complete' ? (cache.sizeBytes ?? model.sizeBytes ?? 0) : 0), 0)
        const tasks = caches.filter(({ cache }) => ACTIVE.has(cache.state))
        return (
          <>
            <PageHead
              title={items.length ? `${items.length} 个模型版本，缓存共 ${bytes(total)}` : '模型'}
              sub="模型按提交版本缓存在各节点，文件逐个校验过。每个部署在运行节点之外默认再保留 1 份热备缓存，节点故障时替代副本可以跳过下载。"
              tabs={<ModelTabs current="models" />}
            >
              <Btn icon={Upload} need="model.write" onClick={() => setOpen('import')}>导入本地模型</Btn>
              <Btn icon={Plus} kind="primary" need="model.write" onClick={() => setOpen('add')}>添加模型</Btn>
            </PageHead>
            {tasks.length > 0 && (
              <Panel title={`下载任务（${tasks.length}）`} note="多个节点下载同一个模型时错峰排队">
                {tasks.map(({ model, cache }) => (
                  <div className="item" key={`${model.id}/${cache.node}`}>
                    <span><a className="entity" href={href('models', model.id)}>{model.name}</a> <span className="muted">→ {cache.node}</span></span>
                    <span className="row"><CacheProgress cache={cache} /><Status info={cacheStatus(cache)} /></span>
                  </div>
                ))}
              </Panel>
            )}
            {items.length > 0 && <Toolbar><Search label="搜索模型、节点" /></Toolbar>}
            <ListTable items={items.filter((m) => match(m.name, m.revision, ...m.caches.map((c) => c.node)))} unit="个模型版本" empty={items.length ? '没有符合条件的模型' : '还没有模型。部署时会自动下载，也可以提前添加。'} head={<tr><th>模型</th><th className="num">大小</th><th>缓存位置</th><th>热备</th><th>被使用</th><th><span className="sr-only">操作</span></th></tr>}>
              {(m) => (
                <tr key={m.id} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('models', m.id))}>
                  <td><a className="entity" href={href('models', m.id)}>{m.name}</a><div className="small muted nowrap"><span className="tag">{sourceLabel(m.source)}</span> <span className="mono">{shortHash(m.revision)}</span></div></td>
                  <td className="num">{bytes(m.sizeBytes)}</td>
                  <td><div className="row gap-1.5!">{m.caches.map((c) => { const info = cacheStatus(c); return <span className="tag" key={c.node}><StatusIcon info={info} size={14} />{c.node} {info.text}</span> })}{m.caches.length === 0 && <span className="muted small">没有缓存</span>}</div></td>
                  <td><Standby model={m} /></td>
                  <td className="small">{m.usedBy?.length ? m.usedBy.map((name) => <div key={name}><a href={href('deployments', name)}>{name}</a></div>) : <span className="muted">无</span>}</td>
                  <td className="nowrap text-right"><LinkBtn small to={modelDeployHref(m)} need="deployment.write">部署</LinkBtn></td>
                </tr>
              )}
            </ListTable>
            <p className="shrink-0 text-[13px] text-muted-foreground">磁盘使用超过高水位时，按最久未使用的顺序清理“未使用”的缓存；使用中、热备和固定的缓存不会被清理。</p>
            {open && <AddDialog mode={open} onClose={() => setOpen(undefined)} />}
          </>
        )
      }}
    </Load>
  )
}

/** 缓存条目上的操作，模型页和节点页共用。 */
export function CacheActions({ cache, name }: { cache: CacheEntry; name: string }) {
  const run = (action: CacheAction, done: string) =>
    act(() => api('post', '/models/{id}/caches/{node}/actions', { path: { id: cache.modelId, node: cache.node }, body: { action } }), done)
  const locked = cache.use === 'used' || cache.use === 'standby'
  const pinned = cache.pinned || cache.use === 'pinned'
  const remove = async () => {
    const ok = await confirmDialog({
      title: '删除这份缓存？',
      body: <p>删除 {cache.node} 上的 {name}（{bytes(cache.sizeBytes)}）。以后用到时要重新下载。</p>,
      confirm: '删除',
      danger: true,
    })
    if (ok) await run('delete', '正在删除')
  }
  return (
    <div className="row tight end">
      {cache.state === 'complete' && (
        <>
          <Btn small kind="ghost" need="model.write" onClick={() => run(pinned ? 'unpin' : 'pin', pinned ? '已取消固定' : '已固定')}>{pinned ? '取消固定' : '固定'}</Btn>
          <Btn small kind="ghost" need="model.write" onClick={() => run('verify', '开始重新校验')}>重新校验</Btn>
        </>
      )}
      {(cache.state === 'failed' || cache.state === 'corrupted') && <Btn small need="model.write" onClick={() => run('download', '开始重新下载')}>重新下载</Btn>}
      <Btn small kind="ghost danger" need="model.write" disabled={locked || cache.state === 'cleaning'} title={locked ? '使用中或热备的缓存不能删除' : undefined} onClick={remove}>删除</Btn>
    </div>
  )
}

export function ModelPage({ id }: { id: string }) {
  const query = useQuery(`model/${id}`, () => api('get', '/models/{id}', { path: { id } }))
  const deployments = useDeployments().data ?? []
  const [warm, setWarm] = useState(false)
  return (
    <Load query={query}>
      {(m) => {
        const complete = m.caches.filter((c) => c.state === 'complete')
        const verifyAll = () => act(
          () => Promise.all(complete.map((c) => api('post', '/models/{id}/caches/{node}/actions', { path: { id: m.id, node: c.node }, body: { action: 'verify' } }))),
          `开始在 ${complete.length} 个节点上重新校验`,
        )
        const remove = async () => {
          const ok = await confirmDialog({
            title: '删除这个模型版本？',
            body: <p>会删除全部 {m.caches.length} 个节点上的缓存和文件清单。</p>,
            confirm: '删除',
            danger: true,
          })
          if (ok && (await act(() => api('delete', '/models/{id}', { path: { id: m.id } }), '已删除'))) go(href('models'))
        }
        const used = (m.usedBy?.length ?? 0) > 0
        return (
          <>
            <PageHead
              crumb={{ to: href('models'), text: '模型' }}
              title={m.name}
              facts={[
                ['来源', sourceLabel(m.source)],
                ['提交版本', <span className="mono" key="r">{m.revision}</span>],
                ['大小', bytes(m.sizeBytes)],
                ['文件', m.files ? `${m.files.length} 个` : '清单还没取到'],
                ['热备', <Standby key="s" model={m} />],
              ]}
            >
              <LinkBtn kind="primary" icon={Rocket} to={modelDeployHref(m)} need="deployment.write">部署</LinkBtn>
              <Btn icon={Server} need="model.write" onClick={() => setWarm(true)}>预热到节点</Btn>
              <Btn need="model.write" disabled={complete.length === 0} onClick={verifyAll}>重新校验</Btn>
              <Btn kind="danger" need="model.write" disabled={used} title={used ? '有部署在使用，不能删除' : undefined} onClick={remove}>删除</Btn>
            </PageHead>
            {m.mirror && (
              <Callout tone="warn" title="从第三方镜像站下载，无法与官方核对">
                <p>文件来自 <code>{m.mirror}</code>。校验用的 sha256 也由镜像站提供，只能证明下载完整，不能证明和官方文件一致。</p>
              </Callout>
            )}
            <Panel title="缓存分布">
              {m.caches.length === 0 ? <Empty>没有节点缓存这个模型</Empty> : (
                <div className="data-table">
                  <table>
                    <thead><tr><th>节点</th><th>用途</th><th>进度与校验</th><th>最近使用</th><th /></tr></thead>
                    <tbody>
                      {m.caches.map((c) => (
                        <tr key={c.node}>
                          <td><a className="entity" href={href('nodes', c.node)}>{c.node}</a></td>
                          <td><Status info={cacheStatus(c)} />{c.pinned && c.use !== 'pinned' && <div className="small muted">已固定</div>}</td>
                          <td><CacheProgress cache={c} /></td>
                          <td className="small muted"><Ago at={c.lastUsedAt} /></td>
                          <td><CacheActions cache={c} name={m.name} /></td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
              <p className="hint">“热备”是为故障迁移保留的完整缓存，放在运行副本的节点之外；“固定”的缓存不会被自动清理。</p>
            </Panel>
            <div className="cols">
              <Panel title="文件" note="只下载引擎需要的文件">
                {m.files?.length ? (
                  <div className="data-table max-h-[30rem] overflow-y-auto">
                    <table>
                      <thead><tr><th>文件</th><th className="num">大小</th><th>sha256</th></tr></thead>
                      <tbody>
                        {m.files.map((f) => (
                          <tr key={f.path}>
                            <td className="mono small">{f.path}</td>
                            <td className="num small">{bytes(f.size)}</td>
                            <td className="mono small muted min-w-45 wrap-anywhere" title={f.sha256}>{f.sha256 ?? '上游没有提供'}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                ) : <Empty>文件清单还没取到</Empty>}
              </Panel>
              <Panel title="被哪些部署使用">
                {m.usedBy?.map((name) => { const d = deployments.find((item) => item.name === name); return <div className="item" key={name}><DeploymentName name={name} color={d?.color} />{d && <span className="muted">{d.spec.engine} {d.spec.engineVersion} · {d.replicas} 个副本</span>}</div> })}
                {!used && <p className="muted">没有部署在使用。磁盘紧张时，没有固定的缓存会被优先清理。</p>}
              </Panel>
            </div>
            {warm && <WarmDialog model={m} onClose={() => setWarm(false)} />}
          </>
        )
      }}
    </Load>
  )
}

function NodeChecks({ nodes, chosen, onChange, single }: { nodes: readonly Node[]; chosen: readonly string[]; onChange: (names: string[]) => void; single?: boolean }) {
  if (nodes.length === 0) return <p className="muted small">没有可选的在线节点</p>
  const name = (n: Node) => <>{n.name} <span className="muted">剩余 {bytes(n.inventory?.disk?.freeBytes)}</span></>
  return (
    <FieldGroup label={single ? '节点' : '下载到这些节点'}>
      {single
        ? <Choices label="节点" value={chosen[0] ?? ''} onChange={(value) => onChange([value])} options={nodes.map((n) => ({ value: n.name, title: n.name, text: `剩余 ${bytes(n.inventory?.disk?.freeBytes)}` }))} />
        : nodes.map((n) => <Check key={n.name} checked={chosen.includes(n.name)} onChange={(on) => onChange(on ? [...chosen, n.name] : chosen.filter((x) => x !== n.name))}>{name(n)}</Check>)}
    </FieldGroup>
  )
}
const useOnline = () => (useNodes().data ?? []).filter((n) => n.state === 'online')

function WarmDialog({ model, onClose }: { model: ModelVersion; onClose: () => void }) {
  const have = new Set(model.caches.map((c) => c.node))
  const nodes = useOnline().filter((n) => !have.has(n.name))
  const [chosen, setChosen] = useState<string[]>([])
  const [pin, setPin] = useState(false)
  const local = model.source === 'imported' || model.source === 'local'
  const save = async () => {
    const ok = await act(
      () => api('post', '/models', { body: { model: { source: model.source, id: model.name, revision: model.revision }, nodes: chosen, pin } }),
      `已安排 ${chosen.length} 个节点下载`,
    )
    if (ok) onClose()
  }
  return (
    <Modal title="预热到节点" onClose={onClose}>
      <p className="hint">提前下载 {model.name}（{bytes(model.sizeBytes)}）。启动副本时可以直接加载。</p>
      {local && <Note status={WARN}>这是本地导入的模型，没有上游可以下载。其他节点需要分别导入，或从共享目录读取。</Note>}
      <NodeChecks nodes={nodes} chosen={chosen} onChange={setChosen} />
      <Check checked={pin} onChange={setPin}>固定：不自动清理</Check>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="model.write" disabled={chosen.length === 0} onClick={save}>开始下载</Btn></ModalFoot>
    </Modal>
  )
}

export function AddDialog({ mode, onClose }: { mode: 'add' | 'import'; onClose: () => void }) {
  const importing = mode === 'import'
  const nodes = useOnline()
  const tokens = (useSecrets().data ?? []).filter((s) => s.type === 'token')
  const [source, setSource] = useState<'huggingface' | 'modelscope'>('huggingface')
  const [id, setId] = useState('')
  const [revision, setRevision] = useState('')
  const [path, setPath] = useState('')
  const [token, setToken] = useState('')
  const [include, setInclude] = useState('')
  const [chosen, setChosen] = useState<string[]>([])
  const [pin, setPin] = useState(false)
  const ready = id.trim() !== '' && chosen.length > 0 && (!importing || path.startsWith('/'))
  const save = async () => {
    const lines = toLines(include)
    const ok = await act(
      () => api('post', '/models', {
        body: {
          model: {
            source: importing ? 'imported' : source,
            id: id.trim(),
            revision: revision.trim() || undefined,
            tokenSecret: (!importing && token) || undefined,
            include: lines.length ? lines : undefined,
          },
          nodes: chosen,
          pin,
          importPath: importing ? path.trim() : undefined,
        },
      }),
      importing ? '开始导入' : '已加入下载任务',
    )
    if (ok) onClose()
  }
  return (
    <Modal title={importing ? '导入本地模型' : '添加模型'} onClose={onClose}>
      <p className="hint">{importing ? '用于完全不能访问外网的环境。导入时计算每个文件的 sha256，生成清单并写入节点的模型缓存。' : '提前把模型下载到指定节点，部署时不用再等。平台不会跨来源替换：选哪个就从哪个下载。'}</p>
      {!importing && <div className="mt"><Segmented label="来源" value={source} options={[['huggingface', 'Hugging Face'], ['modelscope', 'ModelScope']]} onChange={setSource} /></div>}
      {importing && <Field label="节点上的目录（绝对路径）"><Input value={path} onChange={(e) => setPath(e.target.value)} placeholder="/data/DeepSeek-R1" /></Field>}
      <div className="grid2">
        <Field label={importing ? '模型名' : '仓库名'}><Input value={id} onChange={(e) => setId(e.target.value)} placeholder="deepseek-ai/DeepSeek-R1" /></Field>
        <Field label={importing ? '版本号（提交哈希或自定义）' : '版本（可选）'}><Input value={revision} onChange={(e) => setRevision(e.target.value)} placeholder={importing ? 'v1' : 'main'} /></Field>
      </div>
      {!importing && (
        <div className="grid2">
          <Field label="访问令牌（可选）"><Select value={token} onChange={(e) => setToken(e.target.value)}><option value="">用默认配置</option>{tokens.map((s) => <option key={s.name}>{s.name}</option>)}</Select></Field>
          <Field label="只下载这些文件（可选，每行一个通配）"><Textarea className="min-h-9" value={include} onChange={(e) => setInclude(e.target.value)} placeholder="*.safetensors" /></Field>
        </div>
      )}
      <NodeChecks nodes={nodes} chosen={chosen} onChange={setChosen} single={importing} />
      <Check checked={pin} onChange={setPin}>固定：不自动清理</Check>
      {importing && <Note>目录必须已经在所选节点上，这里不上传文件。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="model.write" disabled={!ready} onClick={save}>{importing ? '导入' : '开始下载'}</Btn></ModalFoot>
    </Modal>
  )
}
