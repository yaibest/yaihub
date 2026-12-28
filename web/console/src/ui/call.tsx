// SPDX-License-Identifier: Apache-2.0
// 体验页各类调用共用的部分：发起和取消、报错、由谁处理、添加图片。
import { ImagePlus, X } from 'lucide-react'
import { useEffect, useRef, useState, type ClipboardEvent, type DragEvent, type ReactNode } from 'react'
import type { HandledBy } from '../api/playground.ts'
import { readImage } from '../lib/image.ts'
import { useCan } from '../lib/permissions.ts'
import { href } from '../lib/router.ts'
import { externalOf, targetHref, targetText } from '../lib/targets.ts'
import { Btn, Note } from './basic.tsx'
import { errorText } from './dialog.tsx'
import { BAD } from './status.tsx'

export function By({ service, by, children }: { service: string; by: HandledBy; children: ReactNode }) {
  const platform = useCan('platform.read')
  return (
    <p className="hint" data-testid="handled-by">
      {children}
      {!platform ? null : externalOf(by.deployment) !== undefined ? <> · 由 {service} → <a href={targetHref(by.deployment ?? '')}>{targetText(by.deployment ?? '')}</a> 处理，内容发到了公司外面</> : by.replica || by.deployment ? <> · 由 {service} → {by.deployment ? <a href={href('deployments', by.deployment)}>{by.deployment}</a> : '未知部署'} 的副本 {by.replica ?? '未知'} 处理</> : ' · 响应里没有说明由哪个副本处理'}
    </p>
  )
}

/** 发起一次可以中途取消的调用；离开页面时自动取消。 */
export function useCall() {
  const abort = useRef<AbortController>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => () => abort.current?.abort(), [])
  const run = async (call: (signal: AbortSignal) => Promise<void>) => {
    const controller = new AbortController()
    abort.current = controller
    setBusy(true)
    setError('')
    try {
      await call(controller.signal)
    } catch (e) {
      if (!controller.signal.aborted) setError(errorText(e))
    } finally {
      setBusy(false)
    }
  }
  return { busy, error, run, stop: () => abort.current?.abort() }
}

export const Failure = ({ text }: { text: string }) => (text ? <div role="alert"><Note status={BAD}>{text}</Note></div> : null)

const MAX_IMAGES = 4

/** 选择、拖入或粘贴图片，最多 4 张。enabled 为 false 时不能加。 */
export function useImages(enabled: boolean) {
  const [images, setImages] = useState<readonly string[]>([])
  const [refused, setRefused] = useState('')
  const attach = async (list: Iterable<File>) => {
    const files = [...list].filter((f) => f.type.startsWith('image/'))
    if (!enabled || files.length === 0) return
    setRefused('')
    const read = await Promise.allSettled(files.slice(0, MAX_IMAGES).map(readImage))
    const failed = read.find((r) => r.status === 'rejected')
    const added = read.flatMap((r) => (r.status === 'fulfilled' ? [r.value] : []))
    if (failed) setRefused(errorText(failed.reason))
    else if (images.length + files.length > MAX_IMAGES) setRefused(`一次最多 ${MAX_IMAGES} 张图片，多出来的没有加上`)
    setImages((old) => [...old, ...added].slice(0, MAX_IMAGES))
  }
  /** 放在外层元素上，接收拖入和粘贴的图片。 */
  const drop = {
    onDragOver: (e: DragEvent) => { if (enabled) e.preventDefault() },
    onDrop: (e: DragEvent) => { if (enabled) { e.preventDefault(); void attach(e.dataTransfer.files) } },
    onPaste: (e: ClipboardEvent) => { if (enabled && e.clipboardData.files.length) { e.preventDefault(); void attach(e.clipboardData.files) } },
  }
  const clear = () => {
    setImages([])
    setRefused('')
  }
  return { images, setImages, refused, attach, drop, clear }
}

export function AddImages({ from: { images, attach }, children }: { from: ReturnType<typeof useImages>; children?: ReactNode }) {
  const picker = useRef<HTMLInputElement>(null)
  return (
    <>
      <Btn icon={ImagePlus} aria-label={children ? undefined : '添加图片'} title="也可以把图片拖进来，或直接粘贴" disabled={images.length >= MAX_IMAGES} onClick={() => picker.current?.click()}>{children}</Btn>
      <input ref={picker} type="file" accept="image/*" multiple hidden aria-label="图片文件" onChange={(e) => { void attach(e.target.files ?? []); e.target.value = '' }} />
    </>
  )
}

export function Attached({ from: { images, setImages } }: { from: ReturnType<typeof useImages> }) {
  if (images.length === 0) return null
  return (
    <div className="row tight mb-2">
      {images.map((url, n) => (
        <span key={n} className="attached">
          <img src={url} alt={`要发送的第 ${n + 1} 张图片`} />
          <button type="button" aria-label={`去掉第 ${n + 1} 张图片`} onClick={() => setImages(images.filter((_, i) => i !== n))}><X size={12} aria-hidden /></button>
        </span>
      ))}
    </div>
  )
}
