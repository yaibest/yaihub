// SPDX-License-Identifier: Apache-2.0
import { Upload } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useServices, useVoices } from '../api/hooks.ts'
import { chat, speak, transcribe, type ChatMessage, type ChatStats, type HandledBy } from '../api/playground.ts'
import type { Service } from '../api/types.ts'
import { bytes, num } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { curlFor, pythonFor, useGatewayUrl, type SnippetInput } from '../lib/snippets.ts'
import { Btn, Code, Empty, Load, PageHead, Panel, Segmented, Spinner } from '../ui/basic.tsx'
import { AddImages, Attached, By, Failure, useCall, useImages } from '../ui/call.tsx'
import { OutsideNote } from '../ui/external.tsx'
import { Field, Input, Select, Textarea } from '../ui/form.tsx'
import { SERVICE_STATUS } from '../ui/status.tsx'
import { ImageGeneration } from './PlaygroundImage.tsx'

const MODES = [['chat', '对话'], ['asr', '语音识别'], ['tts', '语音合成'], ['image', '图片生成']] as const
type Mode = (typeof MODES)[number][0]
const modeOf = (s: Service | undefined): Mode => MODES.find(([m]) => m === s?.kind)?.[0] ?? 'chat'
/** 没识别出类型的服务也放在“对话”里，让用户自己试。 */
const fits = (s: Service, mode: Mode) => (mode === 'chat' ? !['asr', 'tts', 'image', 'embedding', 'rerank'].includes(s.kind ?? '') : s.kind === mode)

export function PlaygroundPage({ initial }: { initial?: string }) {
  const query = useServices()
  return (
    <>
      <PageHead title="体验" sub="直接调用已部署的服务，确认它能用。这里的请求和外部调用走同一个网关，用量记在你名下，也遵守项目的调用限额。" />
      <Load query={query}>{(services) => <Playground key={initial} services={services} initial={initial} />}</Load>
    </>
  )
}

function Playground({ services, initial }: { services: readonly Service[]; initial?: string }) {
  const canDeploy = useCan('deployment.write')
  const [mode, setMode] = useState<Mode>(() => modeOf(services.find((s) => s.name === initial)))
  const [chosen, setChosen] = useState(initial)
  const [input, setInput] = useState<SnippetInput>()
  const [language, setLanguage] = useState<'curl' | 'python'>('curl')
  const gateway = useGatewayUrl()
  const list = services.filter((s) => fits(s, mode))
  const service = list.find((s) => s.name === chosen) ?? list[0]
  return (
    <>
      <div><Segmented label="类型" value={mode} options={MODES} onChange={(next) => { setMode(next); setInput(undefined) }} /></div>
      <div className="cols">
        <Panel>
          {service ? (
            <>
              <div className="row mb-4">
                <label className="muted" htmlFor="service">服务</label>
                <Select id="service" className="w-auto max-w-full" value={service.name} onChange={(e) => { setChosen(e.target.value); setInput(undefined) }}>
                  {list.map((s) => <option key={s.name} value={s.name}>{s.name}{s.state === 'available' ? '' : `（${SERVICE_STATUS[s.state].text}）`}</option>)}
                </Select>
              </div>
              <OutsideNote service={service} />
              {mode === 'chat' && <Chat key={service.name} model={service.name} vision={service.vision !== false} onInput={setInput} />}
              {mode === 'asr' && <Asr key={service.name} model={service.name} />}
              {mode === 'tts' && <Tts key={service.name} model={service.name} project={service.project} onInput={setInput} />}
              {mode === 'image' && <ImageGeneration key={service.name} model={service.name} onInput={setInput} />}
            </>
          ) : <Empty>还没有{MODES.find(([m]) => m === mode)?.[1]}类的服务。{canDeploy && <a href={href('hub')}>新建部署</a>}</Empty>}
        </Panel>
        {service && (
          <Panel title="同样的请求，用代码调用" actions={<Segmented label="语言" value={language} options={[['curl', 'curl'], ['python', 'Python']]} onChange={setLanguage} />}>
            <Code text={(language === 'curl' ? curlFor : pythonFor)(gateway, service.name, service.kind, input ?? { image: service.vision })} />
            <p className="hint">把 YAIHUB_KEY 换成你的 API 密钥，没有就到<a href={href('my-keys')}>我的密钥</a>里建一把。</p>
          </Panel>
        )}
      </div>
    </>
  )
}

/** vision 为 false 时不能加图片；不知道模型能不能看图时也可以加，让引擎判断。 */
function Chat({ model, vision, onInput }: { model: string; vision: boolean; onInput: (input: SnippetInput) => void }) {
  const [messages, setMessages] = useState<ChatMessage[]>([])
  const [text, setText] = useState('')
  const files = useImages(vision)
  const { images } = files
  const [stats, setStats] = useState<ChatStats>()
  const { busy, error, run, stop } = useCall()
  const box = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (box.current) box.current.scrollTop = box.current.scrollHeight
  }, [messages])
  const ready = Boolean(text.trim() || images.length)
  const submit = () => {
    const content = text.trim()
    if (!ready || busy) return
    const history = [...messages.filter((m) => m.content || m.images?.length), { role: 'user', content, images } as const]
    setMessages([...history, { role: 'assistant', content: '' }])
    setText('')
    files.clear()
    setStats(undefined)
    onInput({ text: content, image: images.length > 0 })
    void run(async (signal) => {
      setStats(await chat(model, history, (delta) => setMessages((old) => {
        const last = old.at(-1)
        return last ? [...old.slice(0, -1), { ...last, content: last.content + delta }] : old
      }), signal))
    })
  }
  const speed = stats?.tokens && stats.firstTokenMs !== undefined && stats.totalMs > stats.firstTokenMs ? stats.tokens / ((stats.totalMs - stats.firstTokenMs) / 1000) : undefined
  return (
    <div {...files.drop}>
      <div className="chat" ref={box} aria-live="polite">
        {messages.length === 0 && <div className="message assistant">发一条消息试试。</div>}
        {messages.map((m, i) => (m.content || m.images?.length || (busy && i === messages.length - 1)) && (
          <div key={i} className={`message ${m.role}`}>
            {m.images?.length ? <div>{m.images.map((url, n) => <img key={n} src={url} alt={`第 ${n + 1} 张图片`} />)}</div> : null}
            {m.content || (m.role === 'assistant' && <Spinner />)}
          </div>
        ))}
      </div>
      <Attached from={files} />
      <form className="row tight" onSubmit={(e) => { e.preventDefault(); submit() }}>
        {vision && <AddImages from={files} />}
        <Input aria-label="消息" placeholder="输入消息，回车发送" value={text} onChange={(e) => setText(e.target.value)} />
        {busy ? <Btn onClick={stop}>停止</Btn> : <Btn type="submit" kind="primary" disabled={!ready}>发送</Btn>}
        {messages.length > 0 && !busy && <Btn kind="ghost" onClick={() => { setMessages([]); setStats(undefined) }}>清空</Btn>}
      </form>
      <Failure text={files.refused} />
      <Failure text={error} />
      {stats && (
        <By service={model} by={stats}>
          {[stats.firstTokenMs !== undefined && `首 token ${num(stats.firstTokenMs)} ms`, speed && `${num(speed)} token/秒`, `共 ${num(stats.totalMs)} ms`].filter(Boolean).join(' · ')}
        </By>
      )}
    </div>
  )
}

function Asr({ model }: { model: string }) {
  const [file, setFile] = useState<File>()
  const [result, setResult] = useState<Awaited<ReturnType<typeof transcribe>>>()
  const { busy, error, run } = useCall()
  const start = (next: File | undefined) => {
    if (!next || busy) return
    setFile(next)
    setResult(undefined)
    void run(async (signal) => setResult(await transcribe(model, next, signal)))
  }
  return (
    <>
      <label className="drop" onDragOver={(e) => e.preventDefault()} onDrop={(e) => { e.preventDefault(); start(e.dataTransfer.files[0]) }}>
        <Upload size={20} aria-hidden />把音频文件拖到这里，或点击选择
        <div className="small">wav、mp3、flac、m4a 等，以引擎支持的格式为准</div>
        <input type="file" accept="audio/*" className="sr-only" aria-label="音频文件" onChange={(e) => { start(e.target.files?.[0]); e.target.value = '' }} />
      </label>
      {file && <p className="hint">{file.name} · {bytes(file.size)}</p>}
      {busy && <div className="inset"><span className="row"><Spinner />识别中…</span></div>}
      <Failure text={error} />
      {result && <><div className="inset"><b>识别结果</b><p>{result.text || '（没有识别到文字）'}</p></div><By service={model} by={result}>处理 {num(result.ms)} ms</By></>}
    </>
  )
}

function Tts({ model, project, onInput }: { model: string; project?: string; onInput: (input: SnippetInput) => void }) {
  const [text, setText] = useState('您好，这里是智能客服。请问有什么可以帮您？')
  const [voice, setVoice] = useState('default')
  const [format, setFormat] = useState('wav')
  const voices = (useVoices().data ?? []).filter((v) => (!project || v.project === project) && (!v.services?.length || v.services.includes(model)))
  const [result, setResult] = useState<{ url: string; size: number; ms: number } & HandledBy>()
  const { busy, error, run } = useCall()
  const url = result?.url
  useEffect(() => () => { if (url) URL.revokeObjectURL(url) }, [url])
  const submit = () => {
    setResult(undefined)
    onInput({ text, voice, format })
    void run(async (signal) => {
      const { audio, ...rest } = await speak(model, text.trim(), voice.trim(), format, signal)
      setResult({ ...rest, url: URL.createObjectURL(audio), size: audio.size })
    })
  }
  return (
    <>
      <Textarea aria-label="要合成的文字" value={text} onChange={(e) => setText(e.target.value)} className="font-sans text-sm" />
      <div className="grid2">
        <Field label="音色" hint="引擎自带的，或在“音色”页上传的。"><Input list="voices" value={voice} onChange={(e) => setVoice(e.target.value)} placeholder="引擎支持的音色名" /></Field>
        <datalist id="voices">{voices.map((v) => <option key={v.name} value={v.name}>{v.description}</option>)}</datalist>
        <Field label="格式"><Select value={format} onChange={(e) => setFormat(e.target.value)}><option>wav</option><option>mp3</option><option>flac</option></Select></Field>
      </div>
      <div className="mt"><Btn kind="primary" disabled={!text.trim() || busy} onClick={submit}>{busy ? '合成中…' : '合成'}</Btn></div>
      <Failure text={error} />
      {result && <div className="mt"><audio controls src={result.url} /><By service={model} by={result}>{bytes(result.size)} · 处理 {num(result.ms)} ms</By></div>}
    </>
  )
}
