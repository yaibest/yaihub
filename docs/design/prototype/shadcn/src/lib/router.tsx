import * as React from "react"
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from "@/components/ui/alert-dialog"

const HOME = "#/overview"
type Guard = { dirty: boolean; setDirty: (dirty: boolean) => void }
type Query = { params: URLSearchParams; update: (patch: Record<string, string | undefined>, push?: boolean) => void }
const QueryContext = React.createContext<Query>({ params: new URLSearchParams(), update: () => undefined })
const GuardContext = React.createContext<Guard>({ dirty: false, setDirty: () => undefined })

/** 当前地址。有未保存的修改时，点链接、搜索、浏览器后退都会先问一声。 */
export function RouterProvider({ children }: { children: (path: string[]) => React.ReactNode }) {
  const [hash, setHash] = React.useState(() => location.hash || HOME)
  const [dirty, setDirtyState] = React.useState(false)
  const [pending, setPending] = React.useState<{ hash: string; delta?: number }>()
  const live = React.useRef({ hash, dirty: false, index: 0 })
  const setDirty = React.useCallback((next: boolean) => {
    live.current.dirty = next
    setDirtyState(next)
  }, [])

  React.useEffect(() => {
    // 给每条历史记录编号，拦住跳转时才知道该退回几步
    const indexOf = (state: unknown) => (state as { index?: number } | null)?.index
    live.current.index = indexOf(history.state) ?? 0
    history.replaceState({ index: live.current.index }, "")
    const onHash = () => {
      const next = location.hash || HOME
      if (next === live.current.hash) return
      if (live.current.dirty) {
        const to = indexOf(history.state)
        const delta = to === undefined ? undefined : to - live.current.index
        history.go(delta === undefined ? -1 : -delta)
        setPending({ hash: next, delta })
        return
      }
      live.current.index = indexOf(history.state) ?? live.current.index + 1
      history.replaceState({ index: live.current.index }, "")
      live.current.hash = next
      setHash(next)
    }
    const onUnload = (e: BeforeUnloadEvent) => {
      if (live.current.dirty) e.preventDefault()
    }
    window.addEventListener("hashchange", onHash)
    window.addEventListener("beforeunload", onUnload)
    return () => {
      window.removeEventListener("hashchange", onHash)
      window.removeEventListener("beforeunload", onUnload)
    }
  }, [])

  const leave = () => {
    setDirty(false)
    if (pending?.delta !== undefined) history.go(pending.delta)
    else if (pending) location.assign(pending.hash)
    setPending(undefined)
  }
  const [path = "", search = ""] = hash.replace(/^#\//, "").split("?")
  // 换了页面就从头看起；只换页码时由表格自己处理
  React.useLayoutEffect(() => {
    for (const el of document.querySelectorAll("[data-scroll]")) el.scrollTop = 0
  }, [path])
  const query = React.useMemo<Query>(() => ({
    params: new URLSearchParams(search),
    update: (patch, push) => {
      const params = new URLSearchParams(search)
      for (const [key, value] of Object.entries(patch)) {
        if (value) params.set(key, value)
        else params.delete(key)
      }
      const next = `#/${path}${params.size ? `?${params}` : ""}`
      if (next === live.current.hash) return
      if (push) return location.assign(next)
      history.replaceState({ index: live.current.index }, "", next)
      live.current.hash = next
      setHash(next)
    },
  }), [path, search])
  const guard = React.useMemo(() => ({ dirty, setDirty }), [dirty, setDirty])
  return (
    <GuardContext value={guard}>
      <QueryContext value={query}>{children(path.split("/").map(decodeURIComponent))}</QueryContext>
      <AlertDialog open={pending !== undefined} onOpenChange={(open) => !open && setPending(undefined)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>有未保存的修改</AlertDialogTitle>
            <AlertDialogDescription>离开这一页，刚才的修改就会丢失。</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>留在这里</AlertDialogCancel>
            <AlertDialogAction variant="destructive" onClick={leave}>放弃修改并离开</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </GuardContext>
  )
}

/** 地址里 ? 后面的筛选条件和页码。刷新、收藏、后退都还在原处。 */
export const useQuery = () => React.use(QueryContext)

/** 表单把“有没有未保存的修改”告诉路由；表单卸载时自动清掉。 */
export function useDirty(dirty: boolean) {
  const { setDirty } = React.use(GuardContext)
  React.useEffect(() => {
    setDirty(dirty)
    return () => setDirty(false)
  }, [dirty, setDirty])
}
