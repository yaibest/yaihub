// SPDX-License-Identifier: Apache-2.0
import { Download } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { saveBlob } from '../api/client.ts'
import { openLogs, type LogState } from '../api/logs.ts'
import type { LogLine, Replica } from '../api/types.ts'
import { useRoute } from '../lib/router.ts'
import { Btn, Panel } from './basic.tsx'
import { Check, Select } from './form.tsx'
import { REPLICA_STATUS } from './status.tsx'

const MAX_LINES = 5000
const levelClass = (text: string) =>
  /\b(ERROR|CRITICAL|FATAL|Traceback|\w*Error:)/.test(text) ? 'error' : /\bWARN(ING)?\b/.test(text) ? 'warning' : undefined
const STATE_TEXT: Record<LogState, string> = { connecting: '正在连接…', open: '实时', closed: '连接已断开' }

export function LogView({ deployment, replicas }: { deployment: string; replicas: readonly Replica[] }) {
  const initial = useRoute().query.get('replica') ?? ''
  const [replica, setReplica] = useState(initial)
  const [follow, setFollow] = useState(true)
  const [session, setSession] = useState(0)
  const textRef = useRef<string[]>([])
  return (
    <Panel>
      <div className="row mb-3">
        <Select aria-label="副本" className="w-auto max-w-full" value={replica} onChange={(e) => setReplica(e.target.value)}>
          <option value="">全部副本</option>
          {replicas.map((r) => (
            <option key={r.id} value={r.id}>副本 #{r.index} · {r.members.map((m) => m.node).join('、') || '未分配'} · {REPLICA_STATUS[r.state].text}</option>
          ))}
        </Select>
        <div className="-mt-3"><Check checked={follow} onChange={setFollow}>跟随最新</Check></div>
        <span className="space" />
        <Btn small icon={Download} onClick={() => saveBlob(new Blob([textRef.current.join('\n')], { type: 'text/plain' }), `${deployment}.log`)}>下载</Btn>
      </div>
      <Stream key={`${replica}/${follow}/${session}`} deployment={deployment} replica={replica} follow={follow} textRef={textRef} onReconnect={() => setSession(session + 1)} />
      <p className="hint">日志由节点代理实时读取，不在控制面集中存储。只显示最近 {MAX_LINES} 行。</p>
    </Panel>
  )
}

function Stream({ deployment, replica, follow, textRef, onReconnect }: {
  deployment: string
  replica: string
  follow: boolean
  textRef: React.RefObject<string[]>
  onReconnect: () => void
}) {
  const [lines, setLines] = useState<{ id: number; line: LogLine }[]>([])
  const [state, setState] = useState<LogState>('connecting')
  const box = useRef<HTMLPreElement>(null)
  useEffect(() => {
    let pending: { id: number; line: LogLine }[] = []
    let id = 0
    textRef.current = []
    // 日志可能很密，攒 100 毫秒一起显示
    const timer = setInterval(() => {
      if (pending.length === 0) return
      const batch = pending
      pending = []
      textRef.current = [...textRef.current, ...batch.map(({ line }) => `${line.time ?? ''} ${line.text}`.trim())].slice(-MAX_LINES)
      setLines((old) => [...old, ...batch].slice(-MAX_LINES))
    }, 100)
    const close = openLogs(deployment, { replica: replica || undefined, tail: 500, follow }, (line) => pending.push({ id: id++, line }), setState)
    return () => {
      clearInterval(timer)
      close()
    }
  }, [deployment, replica, follow, textRef])
  useEffect(() => {
    if (follow && box.current) box.current.scrollTop = box.current.scrollHeight
  }, [lines, follow])
  return (
    <>
      <pre className="log" ref={box} tabIndex={0} aria-label="日志">
        {lines.map(({ id, line }) => (
          <div key={id} className={levelClass(line.text)}>
            {!replica && <span className="who">{line.replica}{line.member ? `/${line.member}` : ''} </span>}
            {line.time && <span className="time">{line.time} </span>}{line.text}
          </div>
        ))}
        {lines.length === 0 && <span className="time">{state === 'closed' ? '没有收到日志' : '等待日志…'}</span>}
      </pre>
      <div className="row mt small muted" role="status">
        {state === 'closed' && !follow ? '已读完' : STATE_TEXT[state]}
        {state === 'closed' && <Btn small onClick={onReconnect}>重新连接</Btn>}
      </div>
    </>
  )
}
