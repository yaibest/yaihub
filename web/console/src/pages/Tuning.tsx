// SPDX-License-Identifier: Apache-2.0
// 自动调优：先看计划，再依次试几组参数，最后选一组用上。
import { Gauge } from 'lucide-react'
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useQuery } from '../api/query.ts'
import type { Deployment, Tuning, TuningCandidate } from '../api/types.ts'
import { duration, num } from '../lib/format.ts'
import { go, href } from '../lib/router.ts'
import { Ago, Btn, Callout, Empty, Load, Note, PageHead, Panel, Spinner } from '../ui/basic.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { Check } from '../ui/form.tsx'
import { BENCH_STATUS, Status, TUNE_STATUS, WARN } from '../ui/status.tsx'
import { capacityText, sloText } from './Benchmarks.tsx'

const running = (t: Tuning) => !t.finishedAt
const gainText = (gain: number | undefined) => (gain === undefined ? '—' : `${gain > 0 ? '+' : ''}${num(gain)}%`)

/** 部署“容量”标签里的调优记录和入口。 */
export function TuningPanel({ d }: { d: Deployment }) {
  const query = useQuery(`tunings/${d.name}`, () => api('get', '/tunings', { query: { deployment: d.name } }))
  const [planning, setPlanning] = useState(false)
  return (
    <Panel title="自动调优" note="用临时部署依次试几组参数，不动线上的副本" actions={<Btn small icon={Gauge} need="bench.write" onClick={() => setPlanning(true)}>自动调优</Btn>}>
      <Load query={query}>{(items) => (items.length ? (
        <div className="data-table"><table>
          <thead><tr><th>时间</th><th>状态</th><th>试了几组</th><th>结果</th></tr></thead>
          <tbody>{items.map((t) => (
            <tr key={t.id} className="click" onClick={(e) => !(e.target as Element).closest('a') && go(href('tune', t.id))}>
              <td><a className="entity" href={href('tune', t.id)}><Ago at={t.createdAt} /></a>{t.createdBy && <div className="small muted">{t.createdBy}</div>}</td>
              <td><Status info={BENCH_STATUS[t.state]} /></td>
              <td>{t.candidates.length}</td>
              <td className="small">{t.message}</td>
            </tr>
          ))}</tbody>
        </table></div>
      ) : <Empty>还没有调优过</Empty>)}</Load>
      {planning && <PlanDialog d={d} onClose={() => setPlanning(false)} />}
    </Panel>
  )
}

/** 开始前写明试哪几组、要多久、用哪张卡。 */
function PlanDialog({ d, onClose }: { d: Deployment; onClose: () => void }) {
  const plan = useQuery(`tuning-plan/${d.name}/${d.revision}`, () => api('post', '/tunings', { body: { deployment: d.name, dryRun: true } }), 0)
  const [off, setOff] = useState<readonly string[]>([])
  const start = (t: Tuning) => act(async () => {
    const candidates = t.candidates.filter((c, i) => i === 0 || !off.includes(c.title)).map(({ title, values }) => ({ title, values }))
    const created = await api('post', '/tunings', { body: { deployment: d.name, candidates } })
    go(href('tune', created.id))
  }, '调优已开始')
  return (
    <Modal title={`自动调优 ${d.name}`} onClose={onClose}>
      <Load query={plan}>
        {(t) => {
          const count = t.candidates.filter((c, i) => i === 0 || !off.includes(c.title)).length
          const minutes = Math.ceil(((t.estimatedMinutes ?? 0) * count) / t.candidates.length)
          return (
            <>
              <p className="mt">每一组都建一个临时部署，压测后删掉，再试下一组。线上的副本不受影响。每组只改一个参数，和现在的配置比。</p>
              <h3 className="subhead">要试的几组</h3>
              {t.candidates.map((c, i) => (i === 0
                ? <Check key={c.title} checked disabled onChange={() => undefined}>{c.title}（用来对比）</Check>
                : <Check key={c.title} checked={!off.includes(c.title)} onChange={(on) => setOff(on ? off.filter((x) => x !== c.title) : [...off, c.title])}>{c.title}</Check>))}
              <p className="mt">约 <b>{num(minutes)} 分钟</b>{t.placement?.node && <>，占用 {t.placement.node} 上的 {num(t.placement.devices?.length || 1)} 张卡</>}。比的是延迟达标时的最大吞吐（{sloText(t.slo)}）。</p>
              {t.message && <Note status={WARN}>{t.message}。可以先停掉别的部署，再回来调优。</Note>}
              {t.warnings.map((w) => <Note key={w} status={WARN}>{w}</Note>)}
              <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="bench.write" disabled={!!t.message || count < 2} onClick={() => start(t)}>开始</Btn></ModalFoot>
            </>
          )
        }}
      </Load>
    </Modal>
  )
}

export function TuningPage({ id }: { id: string }) {
  const query = useQuery(`tuning/${id}`, () => api('get', '/tunings/{id}', { path: { id } }), 3000)
  return (
    <Load query={query}>
      {(t) => {
        const home = href('deployments', t.deployment, 'capacity')
        const cancel = async () => {
          const ok = await confirmDialog({ title: '停止调优？', body: <p>临时部署会清掉，已经试完的几组结果会保留。</p>, confirm: '停止', danger: true })
          if (ok) await act(() => api('post', '/tunings/{id}/cancel', { path: { id } }), '已停止')
        }
        const remove = async () => {
          const ok = await confirmDialog({ title: '删除这次调优？', body: <p>只删除记录，不影响部署。</p>, confirm: '删除', danger: true })
          if (ok && (await act(() => api('delete', '/tunings/{id}', { path: { id } }), '已删除'))) go(home)
        }
        return (
          <>
            <PageHead
              crumb={{ to: home, text: `${t.deployment} 的容量` }}
              title={`自动调优 ${t.deployment}`}
              facts={[
                ['状态', <Status key="s" info={BENCH_STATUS[t.state]} />],
                ['基于修订', t.revision ?? '—'],
                ['延迟目标', sloText(t.slo)],
                ['用时', t.startedAt && t.finishedAt ? duration((Date.parse(t.finishedAt) - Date.parse(t.startedAt)) / 1000) : `预计 ${num(t.estimatedMinutes ?? 0)} 分钟`],
              ]}
            >
              {running(t) ? <Btn need="bench.write" onClick={cancel}>停止</Btn> : <Btn need="bench.write" kind="danger" onClick={remove}>删除</Btn>}
            </PageHead>
            {running(t) && <Callout title={<><Spinner /> 正在调优</>}><p>{t.message ?? '正在准备'}</p><p className="hint">可以离开这个页面，做完会留在记录里。</p></Callout>}
            {t.state === 'succeeded' && <Callout status={BENCH_STATUS.succeeded} title={t.message ?? '完成'}><p>{t.best ? '看过各组的结果后，可以把推荐的一组用到部署上。' : '不用改。'}</p></Callout>}
            {t.state === 'failed' && <Callout tone="critical" title="调优失败"><p>{t.message}</p></Callout>}
            {t.warnings.map((w) => <Note key={w} status={WARN}>{w}</Note>)}
            <Panel title="各组结果" note="吞吐是达到延迟目标时能承受的最大值">
              <div className="data-table"><table>
                <thead><tr><th>参数</th><th>状态</th><th>最大吞吐</th><th className="num">比现在</th><th className="num">并发</th><th className="num">首 token P95</th><th className="num">token 间隔 P95</th><th /></tr></thead>
                <tbody>{t.candidates.map((c, i) => <Row key={i} t={t} c={c} index={i} />)}</tbody>
              </table></div>
            </Panel>
          </>
        )
      }}
    </Load>
  )
}

function Row({ t, c, index }: { t: Tuning; c: TuningCandidate; index: number }) {
  const best = t.best === index
  const apply = async () => {
    const ok = await confirmDialog({
      title: `把“${c.title}”用到 ${t.deployment} 上？`,
      body: <><p>会产生新修订并滚动更新全部副本。启动参数变成：</p><p className="mono small">{c.args.join(' ') || '（空）'}</p></>,
      confirm: '用这组',
    })
    if (ok && (await act(() => api('post', '/tunings/{id}/apply', { path: { id: t.id }, body: { index } }), '已更新部署'))) go(href('deployments', t.deployment))
  }
  const ms = (v: number | undefined) => (v ? `${num(v, 1)} ms` : '—')
  return (
    <tr>
      <td><b>{c.title}</b>{best && <> <span className="tag">推荐</span></>}<div className="small muted mono">{c.args.join(' ')}</div></td>
      <td><Status info={TUNE_STATUS[c.state]} />{c.message && <div className="small muted">{c.message}</div>}</td>
      <td className="nowrap">{c.capacity ? (c.benchmark ? <a href={href('bench', c.benchmark)}>{capacityText(c.capacity, undefined)}</a> : capacityText(c.capacity, undefined)) : '—'}</td>
      <td className="num">{index === 0 ? '—' : gainText(c.gain)}</td>
      <td className="num">{c.capacity?.concurrency ? num(c.capacity.concurrency) : '—'}</td>
      <td className="num">{ms(c.ttftP95)}</td>
      <td className="num">{ms(c.tpotP95)}</td>
      <td>{index > 0 && c.state === 'done' && <Btn small kind={best ? 'primary' : undefined} need="deployment.write" onClick={apply}>用这组</Btn>}</td>
    </tr>
  )
}
