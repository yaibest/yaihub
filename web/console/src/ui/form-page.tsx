// SPDX-License-Identifier: Apache-2.0
// 整页表单（系统设置、企业账号登录）：左边说明右边控件，保存条停在底部，宽屏有本页目录。
import { createContext, use, useEffect, useRef, useState, type ReactNode } from 'react'
import { Card, CardContent } from '@/components/ui/card'
import type { Permission } from '../lib/permissions.ts'
import { guardLeave } from '../lib/router.ts'
import { Btn } from './basic.tsx'
import { confirmDialog } from './dialog.tsx'

const InPage = createContext(false)

/** 有未保存的修改时，离开页面、后退、刷新都先问一声。 */
export function useUnsaved(dirty: boolean): void {
  useEffect(() => {
    if (!dirty) return
    guardLeave(() => confirmDialog({ title: '有未保存的修改', body: <p>离开这一页，刚才的修改就会丢失。</p>, confirm: '放弃修改并离开', cancel: '留在这里', danger: true, stay: true }))
    const onUnload = (e: BeforeUnloadEvent) => e.preventDefault()
    window.addEventListener('beforeunload', onUnload)
    return () => {
      guardLeave(undefined)
      window.removeEventListener('beforeunload', onUnload)
    }
  }, [dirty])
}

export function FormPage({ dirty, problem, need, onSave, onReset, children }: {
  dirty: boolean
  /** 不能保存的原因。 */
  problem?: string
  need: Permission
  onSave: () => unknown
  onReset: () => void
  children: ReactNode
}) {
  useUnsaved(dirty)
  const box = useRef<HTMLDivElement>(null)
  return (
    <>
      <div className="shrink-0 xl:grid xl:grid-cols-[minmax(0,1fr)_11rem] xl:gap-12">
        <div ref={box} className="flex flex-col gap-4"><InPage value>{children}</InPage></div>
        <Outline box={box} />
      </div>
      {dirty && (
        <div role="status" className="sticky bottom-0 z-30 -mx-4 mt-auto -mb-6 flex shrink-0 animate-in flex-wrap items-center gap-3 border-t bg-card px-4 py-3 fade-in slide-in-from-bottom-4 sm:-mx-6 sm:px-6 lg:-mx-8 lg:px-8">
          <span className={problem ? 'text-destructive' : 'font-medium'}>{problem ?? '有未保存的修改'}</span>
          <div className="ml-auto flex gap-3">
            <Btn kind="ghost" onClick={onReset}>放弃</Btn>
            <Btn kind="primary" need={need} disabled={Boolean(problem)} onClick={onSave}>保存</Btn>
          </div>
        </div>
      )}
    </>
  )
}

/** 表单里的一段。在整页表单里是一块面板，在弹窗里只是一个小标题。 */
export function FormSection({ title, note, actions, children }: { title: string; note?: ReactNode; actions?: ReactNode; children: ReactNode }) {
  const inPage = use(InPage)
  if (!inPage) return <section><h3 className="subhead">{title}</h3>{note && <p className="hint">{note}</p>}{children}</section>
  return (
    <Card render="section" data-section={title} className="scroll-mt-32">
      <CardContent className="grid gap-6 lg:grid-cols-[14rem_minmax(0,46rem)] lg:gap-14 lg:py-1">
        <div className="flex flex-col items-start gap-1.5">
          <h2 className="font-heading text-[15px] font-semibold">{title}</h2>
          {note && <p className="text-[13px] leading-relaxed text-muted-foreground">{note}</p>}
          {actions && <div className="mt-2">{actions}</div>}
        </div>
        <div className="min-w-0 [&>:first-child]:mt-0">{children}</div>
      </CardContent>
    </Card>
  )
}

function Outline({ box }: { box: React.RefObject<HTMLDivElement | null> }) {
  const [titles, setTitles] = useState<string[]>([])
  const [current, setCurrent] = useState<string>()
  useEffect(() => {
    const all = () => [...(box.current?.querySelectorAll<HTMLElement>('[data-section]') ?? [])]
    const scroller = box.current?.closest<HTMLElement>('[data-scroll]')
    const update = () => {
      const list = all()
      setTitles(list.map((el) => el.dataset.section ?? ''))
      const atEnd = scroller && scroller.scrollTop > 0 && scroller.scrollTop + scroller.clientHeight >= scroller.scrollHeight - 2
      const now = atEnd ? list.at(-1) : (list.filter((el) => el.getBoundingClientRect().top <= 180).at(-1) ?? list[0])
      setCurrent(now?.dataset.section)
    }
    const frame = requestAnimationFrame(update)
    scroller?.addEventListener('scroll', update, { passive: true })
    return () => {
      cancelAnimationFrame(frame)
      scroller?.removeEventListener('scroll', update)
    }
  }, [box])
  return (
    <nav aria-label="本页内容" className="sticky top-36 hidden self-start xl:block">
      <ul className="flex flex-col gap-1 border-l">
        {titles.map((t) => (
          <li key={t}>
            <button type="button" aria-current={t === current || undefined}
              onClick={() => [...(box.current?.querySelectorAll<HTMLElement>('[data-section]') ?? [])].find((el) => el.dataset.section === t)?.scrollIntoView({ block: 'start', behavior: 'smooth' })}
              className="-ml-px w-full cursor-pointer border-l border-transparent py-1.5 pl-4 text-left text-[13px] text-muted-foreground outline-none hover:text-foreground focus-visible:text-foreground aria-[current=true]:border-foreground aria-[current=true]:font-medium aria-[current=true]:text-foreground">{t}</button>
          </li>
        ))}
      </ul>
    </nav>
  )
}
