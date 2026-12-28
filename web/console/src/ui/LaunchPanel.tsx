// SPDX-License-Identifier: Apache-2.0
// 启动方式：来自哪里、用哪个镜像、可以开关的功能，以及和官方命令的逐项对照。
import { ArrowUpRight } from 'lucide-react'
import type { LaunchChange, Recommendation } from '../api/types.ts'
import { countChanges, CHANGE_LABEL, sortChanges } from '../lib/launch.ts'
import { commandHref } from '../lib/hub.ts'
import { useCan } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { Btn, Code, LinkBtn, Note, Panel, Spinner, Tag } from './basic.tsx'
import { Check, FieldGroup } from './form.tsx'
import { WARN } from './status.tsx'

const day = (date: string) => /^\d{4}-(\d\d-\d\d)/.exec(date)?.[1] ?? date

export function LaunchPanel({ result: r, changes, stale, onFeature, onImage }: {
  result: Recommendation
  changes: readonly LaunchChange[] | undefined
  stale: boolean
  onFeature: (name: string, on: boolean) => void
  onImage: (official: boolean) => void
}) {
  const launch = r.launch
  const catalog = useCan('engine.write')
  if (!launch) return null
  const from = launch.kind === 'none' ? launch.title : `启动方式来自${launch.kind === 'official' ? ' ' : ''}${launch.title}`
  return (
    <Panel title="启动方式" actions={stale ? <Spinner /> : undefined}>
      <p>
        {from}{launch.updated && `，${day(launch.updated)} 更新`}
        {launch.url && <>&emsp;<a href={launch.url} target="_blank" rel="noreferrer" className="inline-flex items-center gap-0.5">官方网页<ArrowUpRight className="size-3.5" aria-hidden /></a></>}
      </p>
      {launch.problem && <Note status={WARN}>{launch.problem}</Note>}
      {r.image?.text && r.image.state !== 'ok' && (
        <>
          <Note status={r.image.state === 'special' && r.image.used ? undefined : WARN}>{r.image.text}</Note>
          <div className="row tight mt-2">
            <Btn small onClick={() => onImage(!r.image?.used)}>{r.image.used ? `改用引擎版本 ${r.engineVersion}` : '用官方的镜像'}</Btn>
            {r.image.state === 'old' && !r.image.used && catalog && <LinkBtn small to={href('engines')}>更新引擎目录</LinkBtn>}
          </div>
        </>
      )}
      {(r.features?.length ?? 0) > 0 && (
        <FieldGroup label="可以开关的功能">
          {r.features?.map((f) => (
            <Check key={f.name} checked={f.on} disabled={Boolean(f.problem) || stale} onChange={(on) => onFeature(f.name, on)}>
              {f.title}{f.on !== f.default && <span className="muted small">（官方默认{f.default ? '开' : '关'}）</span>}
              {(f.problem ?? f.description) && <span className="block small muted">{f.problem ?? f.description}</span>}
            </Check>
          ))}
        </FieldGroup>
      )}
      {changes && changes.length > 0 && (
        <details className="mt">
          <summary>和{launch.kind === 'command' ? '粘贴的命令' : '官方命令'}对照：{countChanges(changes)}</summary>
          <Changes items={changes} original={launch.kind === 'command' ? '命令里' : '官方'} />
        </details>
      )}
      {launch.command && <details className="mt"><summary>{launch.kind === 'command' ? '粘贴的命令' : '官方命令'}</summary><Code text={launch.command} fixed /></details>}
      {(r.commands?.length ?? 0) > 0 && (
        <>
          <h4>模型说明里写了启动命令，可以选一条</h4>
          {r.commands?.map((c) => (
            <div className="item" key={c.command}><pre className="small min-w-0 overflow-x-auto">{c.command}</pre><LinkBtn small to={commandHref(c.command, r.ref.source)}>用这条</LinkBtn></div>
          ))}
        </>
      )}
    </Panel>
  )
}

function Changes({ items, original }: { items: readonly LaunchChange[]; original: string }) {
  const value = (v: string | undefined, has: boolean) => (v ? <code className="wrap-anywhere">{v}</code> : <span className="muted">{has ? '打开' : '—'}</span>)
  return (
    <div className="data-table mt-2"><table>
      <thead><tr><th>参数</th><th className="min-w-28">{original}</th><th className="min-w-28">现在</th><th className="min-w-44">为什么</th></tr></thead>
      <tbody>
        {sortChanges(items).map((c) => (
          <tr key={`${c.env ? 'env' : 'arg'}/${c.name}`}>
            <td className="nowrap"><code>{c.name}</code> {c.env && <Tag>环境变量</Tag>}</td>
            <td>{value(c.from, c.kind !== 'added')}</td>
            <td>{value(c.to, c.kind !== 'removed')}</td>
            <td><b>{CHANGE_LABEL[c.kind]}</b><span className="block small muted">{c.reason}</span></td>
          </tr>
        ))}
      </tbody>
    </table></div>
  )
}
