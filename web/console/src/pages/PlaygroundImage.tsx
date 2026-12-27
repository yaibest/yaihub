// SPDX-License-Identifier: Apache-2.0
// 体验图片生成：写提示词出图；加了参考图就改图。图片只在浏览器里，平台不保存。
import { Download } from 'lucide-react'
import { useState } from 'react'
import { drawImages, type DrawnImages } from '../api/playground.ts'
import { num } from '../lib/format.ts'
import type { SnippetInput } from '../lib/snippets.ts'
import { Btn, Spinner } from '../ui/basic.tsx'
import { AddImages, Attached, By, Failure, useCall, useImages } from '../ui/call.tsx'
import { Field, Input, Select, Textarea } from '../ui/form.tsx'

const SIZES = ['512x512', '1024x1024', '1024x768', '768x1024', '1536x1024', '1024x1536', '2048x2048'] as const
const COUNTS = [1, 2, 3, 4]

export function ImageGeneration({ model, onInput }: { model: string; onInput: (input: SnippetInput) => void }) {
  const [prompt, setPrompt] = useState('雪地里的一只红狐狸，清晨的阳光，写实摄影')
  const [size, setSize] = useState<string>()
  const [count, setCount] = useState(1)
  const [steps, setSteps] = useState('')
  const [result, setResult] = useState<DrawnImages>()
  const refs = useImages(true)
  const { busy, error, run, stop } = useCall()
  const editing = refs.images.length > 0
  // 不选尺寸时，改图跟着参考图走
  const wanted = size ?? (editing ? '' : '1024x1024')
  const submit = () => {
    const input = { text: prompt.trim(), size: wanted || undefined, count, steps: Math.floor(Number(steps)) || undefined }
    setResult(undefined)
    onInput({ ...input, image: editing })
    void run(async (signal) => setResult(await drawImages(model, { ...input, images: refs.images }, signal)))
  }
  return (
    <div {...refs.drop}>
      <Textarea aria-label="提示词" value={prompt} onChange={(e) => setPrompt(e.target.value)} className="font-sans text-sm" placeholder={editing ? '写要怎么改，例如：把背景换成海边' : '写想要的画面'} />
      <div className="mt"><Attached from={refs} /></div>
      <div className="row tight">
        <AddImages from={refs}>添加参考图</AddImages>
        <span className="small muted">{editing ? '会按提示词修改或合并这些图片。' : '可选。加了就在原图上修改，需要模型支持。'}</span>
      </div>
      <div className="grid3">
        <Field label="尺寸">
          <Select value={wanted} onChange={(e) => setSize(e.target.value)}>
            {editing && <option value="">和参考图一样</option>}
            {SIZES.map((s) => <option key={s} value={s}>{s.replace('x', ' × ')}</option>)}
          </Select>
        </Field>
        <Field label="张数"><Select value={String(count)} onChange={(e) => setCount(Number(e.target.value))}>{COUNTS.map((n) => <option key={n} value={String(n)}>{n}</option>)}</Select></Field>
        <Field label="步数" hint="留空用部署的默认值。"><Input type="number" min={1} max={200} value={steps} onChange={(e) => setSteps(e.target.value)} placeholder="默认" /></Field>
      </div>
      <div className="row mt">
        <Btn kind="primary" disabled={!prompt.trim() || busy} onClick={submit}>{editing ? '修改图片' : '生成'}</Btn>
        {busy && <><Btn onClick={stop}>停止</Btn><span className="row tight"><Spinner />生成中，通常要几秒到几分钟…</span></>}
      </div>
      <Failure text={refs.refused} />
      <Failure text={error} />
      {result && (
        <>
          <div className="drawn" data-many={result.images.length > 1 || undefined}>
            {result.images.map((url, i) => (
              <figure key={i}>
                <img src={url} alt={`生成的第 ${i + 1} 张图片`} />
                <a href={url} download={`${model}-${i + 1}.${result.format}`} aria-label={`下载第 ${i + 1} 张图片`} title="下载"><Download size={16} aria-hidden /></a>
              </figure>
            ))}
          </div>
          <By service={model} by={result}>{result.size && `${result.size.replace('x', ' × ')} · `}共 {num(result.ms / 1000, 1)} 秒</By>
        </>
      )}
    </div>
  )
}
