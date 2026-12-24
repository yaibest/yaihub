// SPDX-License-Identifier: Apache-2.0
// 弹窗、确认框、轻提示，以及“执行一个操作”的统一错误处理。
import { cn } from 'cn'
import { useEffect, useRef, useSyncExternalStore, type ReactNode } from 'react'
import { toast as show } from 'sonner'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Dialog, DialogBody, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Sheet, SheetContent, SheetHeader, SheetTitle } from '@/components/ui/sheet'
import { Toaster } from '@/components/ui/sonner'
import { ApiError } from '../api/client.ts'
import { refreshAll } from '../api/query.ts'

interface ModalProps {
  title: ReactNode
  onClose: () => void
  children: ReactNode
}
/** 离开当前页面（例如浏览器后退）时，弹窗针对的内容已经不在了，要关掉。 */
function useCloseOnLeave(onClose: () => void) {
  const close = useRef(onClose)
  useEffect(() => {
    close.current = onClose
  })
  useEffect(() => {
    const onLeave = () => close.current()
    window.addEventListener('hashchange', onLeave)
    return () => window.removeEventListener('hashchange', onLeave)
  }, [])
}
/** 上面还压着确认框，或者点的是轻提示时，不关下面的弹窗。 */
const covered = (event: Event) =>
  state.confirms.length > 0 || (event.target instanceof Element && event.target.closest('[data-sonner-toaster]') !== null)

/** 弹窗。小：确认和一两个字段；中：普通表单；大：字段多的表单。只有中间滚动，底部按钮用 ModalFoot。 */
export function Modal({ title, onClose, size = 'md', children }: ModalProps & { size?: 'sm' | 'md' | 'lg' }) {
  useCloseOnLeave(onClose)
  return (
    <Dialog open onOpenChange={(open, details) => !open && !covered(details.event) && onClose()}>
      <DialogContent size={size}>
        <DialogHeader><DialogTitle>{title}</DialogTitle></DialogHeader>
        <DialogBody className="has-data-modal-foot:pb-0 [&>:first-child]:mt-0">{children}</DialogBody>
      </DialogContent>
    </Dialog>
  )
}

/** 从右侧滑出的编辑面板，编辑时还能看到列表。 */
export function Drawer({ title, onClose, children }: ModalProps) {
  useCloseOnLeave(onClose)
  return (
    <Sheet open onOpenChange={(open, details) => !open && !covered(details.event) && onClose()}>
      <SheetContent>
        <SheetHeader><SheetTitle>{title}</SheetTitle></SheetHeader>
        <div className="flex min-h-0 flex-1 flex-col overflow-y-auto px-6 sm:px-8 [&>:first-child]:mt-0">{children}</div>
      </SheetContent>
    </Sheet>
  )
}

/** 弹窗底部的按钮，内容滚动时始终可见。 */
export const ModalFoot = ({ children, flush }: { children: ReactNode; /** 上面的内容已经贴边，不再留空。 */ flush?: boolean }) => (
  <div data-modal-foot className={cn('sticky bottom-0 z-10 -mx-6 mt-auto flex flex-wrap justify-end gap-3 border-t bg-popover px-6 py-4 sm:-mx-8 sm:px-8', !flush && 'in-data-[slot=dialog-body]:mt-6')}>{children}</div>
)

interface ConfirmOptions {
  title: string
  body: ReactNode
  confirm: string
  cancel?: string
  /** 地址变化时不关。用于“有未保存的修改”，它就是因为要离开才弹出来的。 */
  stay?: boolean
  danger?: boolean
}
interface Pending extends ConfirmOptions {
  id: number
  resolve: (ok: boolean) => void
}
let state: { confirms: Pending[] } = { confirms: [] }
let nextId = 0
const listeners = new Set<() => void>()
const update = (confirms: Pending[]) => {
  state = { confirms }
  listeners.forEach((fn) => fn())
}

export function confirmDialog(options: ConfirmOptions): Promise<boolean> {
  return new Promise((resolve) => {
    const id = ++nextId
    const done = (ok: boolean) => {
      update(state.confirms.filter((item) => item.id !== id))
      resolve(ok)
    }
    update([...state.confirms, { ...options, id, resolve: done }])
  })
}

export const toast = (text: string, ms = 2200): void => {
  show(text, { duration: ms })
}

export function DialogHost() {
  const { confirms } = useSyncExternalStore(
    (fn) => {
      listeners.add(fn)
      return () => listeners.delete(fn)
    },
    () => state,
  )
  useEffect(() => {
    // 离开当前页面时，要确认的事已经不在了
    const onLeave = () => state.confirms.filter((item) => !item.stay).forEach((item) => item.resolve(false))
    window.addEventListener('hashchange', onLeave)
    return () => window.removeEventListener('hashchange', onLeave)
  }, [])
  return (
    <>
      {confirms.map((item) => (
        <AlertDialog key={item.id} open onOpenChange={(open) => !open && item.resolve(false)}>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>{item.title}</AlertDialogTitle>
              <AlertDialogDescription render={<div className="flex flex-col gap-2" />}>{item.body}</AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>{item.cancel ?? '取消'}</AlertDialogCancel>
              <AlertDialogAction variant={item.danger ? 'destructive' : 'default'} onClick={() => item.resolve(true)}>{item.confirm}</AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      ))}
      <Toaster position="top-center" />
    </>
  )
}

/** 用户在确认框里点了取消。 */
export class Cancelled extends Error {}

/** 服务端返回 confirm_required 时，请用户看过风险，再带上确认标记重发同一个请求。 */
export async function withConfirm<T>(title: string, confirm: string, run: (confirmed?: true) => Promise<T>): Promise<T> {
  try {
    return await run()
  } catch (error) {
    if (!(error instanceof ApiError) || error.code !== 'confirm_required') throw error
    if (!(await confirmDialog({ title, body: <p>{error.message}</p>, confirm, danger: true }))) throw new Cancelled()
    return run(true)
  }
}

/** 只有 1 个副本时，更新会中断服务，要用户同意先停后起。 */
export const withDowntime = <T,>(run: (allowDowntime?: true) => Promise<T>): Promise<T> =>
  withConfirm('这次操作会中断服务', '允许中断并继续', run)
/** 引擎没有限制显存的参数，和别的副本共享一张卡有风险。 */
export const withShared = <T,>(run: (confirmShared?: true) => Promise<T>): Promise<T> =>
  withConfirm('共享一张卡有风险', '仍然共享', run)
/** 保存部署时要确认的是哪一种风险，看它是不是和别的副本共享一张卡。 */
export const saveDeployment = <T,>(shared: boolean, run: (flags: { confirmShared?: true; allowDowntime?: true }) => Promise<T>): Promise<T> =>
  shared ? withShared((confirmShared) => run({ confirmShared })) : withDowntime((allowDowntime) => run({ allowDowntime }))

export const errorText = (error: unknown): string => (error instanceof Error ? error.message : String(error))

/** 执行一个操作：成功时提示，内容被别人改过时请用户重新加载，其他错误显示原因。 */
export async function act(run: () => Promise<unknown>, done?: string, onReload: () => void = refreshAll): Promise<boolean> {
  try {
    await run()
    if (done) toast(done)
    return true
  } catch (error) {
    if (error instanceof Cancelled) return false
    if (error instanceof ApiError && error.isStale) {
      const reload = await confirmDialog({
        title: '没有保存：内容已经变化',
        body: <p>{error.message}</p>,
        confirm: '重新加载',
      })
      if (reload) onReload()
    } else toast(errorText(error), 7000)
    return false
  }
}
