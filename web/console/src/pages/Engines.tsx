// SPDX-License-Identifier: Apache-2.0
import { Plus, RefreshCw } from 'lucide-react'
import { useRef, useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, useEngines, useEngineVersions, useSettings } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Engine, EngineVersion, Schemas } from '../api/types.ts'
import { readYamlField, setYamlFields, yamlError } from '../lib/engineYaml.ts'
import { go, href } from '../lib/router.ts'
import { Btn, Code, Empty, Load, Note, PageHead, Panel } from '../ui/basic.tsx'
import { Field, Input, Textarea } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { BAD, WARN } from '../ui/status.tsx'

export function EnginesPage({ engine, version }: { engine?: string; version?: string }) {
  const engines = useEngines()
  const settings = useSettings().data
  const { data: catalog } = useQuery('catalog', () => api('get', '/catalog'), 0)
  const [refreshing, setRefreshing] = useState(false)
  return (
    <>
      <PageHead title="引擎" sub="引擎版本只是一份配置：镜像加启动方式。引擎发新版时新增一个版本即可，平台不需要升级。">
        <Btn icon={RefreshCw} need="settings.write" onClick={() => setRefreshing(true)}>更新目录</Btn>
      </PageHead>
      {catalog && catalog.changes.length > 0 && (
        <Note>远程目录里有 {catalog.changes.length} 处新内容，看过以后再决定要不要更新。<Btn small need="settings.write" onClick={() => setRefreshing(true)}>查看</Btn></Note>
      )}
      {catalog?.problem && <Note status={WARN}>最近一次检查远程目录没有成功：{catalog.problem}</Note>}
      <Load query={engines}>
        {(list) => {
          const current = list.find((e) => e.name === engine) ?? list[0]
          if (!current) return <Panel><Empty>没有引擎</Empty></Panel>
          return (
            <>
              <div className="options shrink-0">
                {list.map((e) => (
                  <button key={e.name} type="button" className="option" aria-pressed={e === current} onClick={() => go(href('engines', e.name))}>
                    <b>{e.title}</b><span>{e.description ? `${e.description} · ` : ''}{e.versions.length} 个版本</span>
                  </button>
                ))}
              </div>
              <Versions key={current.name} engine={current} selected={version} />
            </>
          )
        }}
      </Load>
      {refreshing && <RefreshDialog url={settings?.catalogUrl} ready={Boolean(settings?.catalogPublicKey)} onClose={() => setRefreshing(false)} />}
    </>
  )
}

function Versions({ engine, selected }: { engine: Engine; selected?: string }) {
  const query = useEngineVersions(engine.name)
  const deployments = useDeployments().data ?? []
  const [editor, setEditor] = useState<{ from: EngineVersion; create: boolean }>()
  const using = (version: string) => deployments.filter((d) => d.spec.engine === engine.name && d.spec.engineVersion === version).length
  return (
    <Load query={query}>
      {(items) => {
        // 顺序以引擎的版本列表为准
        const list = items.toSorted((a, b) => engine.versions.indexOf(a.name) - engine.versions.indexOf(b.name))
        const current = list.find((v) => v.name === selected) ?? list[0]
        if (!current) return <Panel><Empty>这个引擎还没有版本</Empty></Panel>
        const remove = async () => {
          const ok = await confirmDialog({ title: `删除版本 ${current.name}？`, body: <p>已有的修订保存了自己的配置快照，不受影响。</p>, confirm: '删除', danger: true })
          if (ok && (await act(() => api('delete', '/engines/{engine}/versions/{version}', { path: { engine: engine.name, version: current.name } }), '已删除'))) go(href('engines', engine.name))
        }
        const inUse = using(current.name)
        return (
          <div className="cols even">
            <Panel title={`${engine.title} 的版本`} actions={<Btn small kind="primary" icon={Plus} need="engine.write" onClick={() => setEditor({ from: current, create: true })}>新增版本</Btn>}>
              <div className="data-table">
                <table>
                  <thead><tr><th>版本</th><th>镜像</th><th className="num">在用</th></tr></thead>
                  <tbody>
                    {list.map((v) => (
                      <tr key={v.name} className="click" onClick={() => go(href('engines', engine.name, v.name))}>
                        <td><a className="entity" href={href('engines', engine.name, v.name)} aria-current={v === current || undefined}>{v.name}</a> {v.builtin && <span className="tag">内置</span>} {v === current && <span className="tag">查看中</span>}</td>
                        <td className="mono small" >{v.spec.image}</td>
                        <td className="num">{using(v.name)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </Panel>
            <Panel title={`${current.name} 的配置`} note="占位符在启动时替换" actions={!current.builtin && (
              <span className="row tight">
                <Btn small need="engine.write" onClick={() => setEditor({ from: current, create: false })}>编辑</Btn>
                <Btn small kind="danger" need="engine.write" disabled={inUse > 0} title={inUse ? '有部署在使用' : undefined} onClick={remove}>删除</Btn>
              </span>
            )}>
              <Code text={current.yaml} />
            </Panel>
            {editor && <VersionEditor engine={engine} from={editor.from} create={editor.create} onClose={() => setEditor(undefined)} />}
          </div>
        )
      }}
    </Load>
  )
}

/** 新增版本默认复制现有版本，通常只改名字和镜像。 */
export function VersionEditor({ engine, from, create, onClose }: { engine: Engine; from: EngineVersion; create: boolean; onClose: () => void }) {
  const [yaml, setYaml] = useState(() => (create ? setYamlFields(from.yaml, { name: '' }) : from.yaml))
  const name = readYamlField(yaml, 'name')
  const image = readYamlField(yaml, 'image')
  const error = yamlError(yaml)
  const taken = create && engine.versions.includes(name)
  // 名字没改而镜像标签像版本号时，顺手填上名字
  const setImage = (next: string) => {
    const tag = /:([\w.-]+)$/.exec(next)?.[1]
    const old = /:([\w.-]+)$/.exec(image)?.[1]
    setYaml(setYamlFields(yaml, { image: next, ...(create && tag && (name === '' || name === old) ? { name: tag } : {}) }))
  }
  const save = async () => {
    const ok = await act(
      () => create
        ? api('post', '/engines/{engine}/versions', { path: { engine: engine.name }, body: { yaml } })
        : api('put', '/engines/{engine}/versions/{version}', { path: { engine: engine.name, version: from.name }, body: { yaml, version: from.version } }),
      create ? `已新增版本 ${name}` : '已保存',
      onClose,
    )
    if (!ok) return
    onClose()
    go(href('engines', engine.name, name))
  }
  return (
    <Modal title={create ? `复制 ${from.name} 新增版本` : `编辑 ${from.name}`} size="lg" onClose={onClose}>
      <div className="grid2">
        <Field label="镜像"><Input value={image} disabled={Boolean(error)} onChange={(e) => setImage(e.target.value)} /></Field>
        <Field label="版本名"><Input value={name} disabled={!create || Boolean(error)} placeholder="v0.36.0" onChange={(e) => setYaml(setYamlFields(yaml, { name: e.target.value }))} /></Field>
      </div>
      <p className="hint">{create ? `其余配置沿用 ${from.name}，通常只需要改镜像标签。` : '改动只影响以后创建的修订，正在运行的副本不变。'}</p>
      <Field label="完整配置"><Textarea className="min-h-80" spellCheck={false} value={yaml} onChange={(e) => setYaml(e.target.value)} /></Field>
      {error && <Note status={BAD}>YAML 写法有误：{error}</Note>}
      {taken && <Note status={BAD}>已经有叫 {name} 的版本了</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="engine.write" disabled={Boolean(error) || !name || !image || taken} onClick={save}>保存</Btn></ModalFoot>
    </Modal>
  )
}

/** 更新引擎版本、模型配方、诊断规则和压测工具：从远程目录，或选一个文件。 */
function RefreshDialog({ url, ready, onClose }: { url?: string; ready: boolean; onClose: () => void }) {
  const [found, setFound] = useState<{ result: Schemas['CatalogRefreshResult']; catalog?: string }>()
  const picker = useRef<HTMLInputElement>(null)
  const check = (catalog?: string) => act(async () => {
    setFound(undefined)
    setFound({ catalog, result: await api('post', '/engines/refresh', { body: { catalog } }) })
  })
  const apply = async () => {
    if (found && (await act(() => api('post', '/engines/refresh', { body: { catalog: found.catalog, confirm: found.result.digest } }), '目录已更新'))) onClose()
  }
  const changes = found?.result.changes ?? []
  return (
    <Modal title="更新目录" onClose={onClose}>
      <p className="hint">引擎版本、模型配方、诊断规则和压测工具一起更新。先核对签名，列出变化，确认后才生效；已有的部署不受影响，也不会自动下载镜像。</p>
      {!ready && <Note status={WARN}>还没有填签名公钥，没法核对目录是谁发布的。请先到<a href={href('settings', 'platform')} onClick={onClose}>系统设置</a>里填写。</Note>}
      <div className="inset">
        {!found ? '还没有检查' : changes.length ? changes.map((c) => <div key={c}>{c}</div>) : '没有新内容。'}
      </div>
      <input ref={picker} type="file" accept=".json,application/json" hidden aria-label="目录文件" onChange={async (e) => { const file = e.target.files?.[0]; e.target.value = ''; if (file) await check(await file.text()) }} />
      <ModalFoot>
        <Btn kind="ghost" onClick={onClose}>关闭</Btn>
        <Btn need="settings.write" disabled={!ready} onClick={() => picker.current?.click()}>选择文件</Btn>
        {changes.length > 0
          ? <Btn kind="primary" need="settings.write" onClick={apply}>确认生效</Btn>
          : <Btn kind="primary" need="settings.write" disabled={!ready || !url} title={url ? undefined : '没有填远程目录的地址；没有外网时可以选择文件'} onClick={() => check()}>检查更新</Btn>}
      </ModalFoot>
    </Modal>
  )
}
