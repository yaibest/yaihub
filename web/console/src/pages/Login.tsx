// SPDX-License-Identifier: Apache-2.0
import { cn } from 'cn'
import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { buttonVariants } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { api, API_PREFIX } from '../api/client.ts'
import { clearQueries, useQuery } from '../api/query.ts'
import { setToken } from '../api/session.ts'
import { useRoute } from '../lib/router.ts'
import { Btn, Note, Spinner } from '../ui/basic.tsx'
import { Field, Input } from '../ui/form.tsx'
import { errorText, ModalFoot, toast } from '../ui/dialog.tsx'
import { BAD } from '../ui/status.tsx'

function useSubmit(run: () => Promise<void>) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const submit = async (event: FormEvent) => {
    event.preventDefault()
    setBusy(true)
    setError('')
    try {
      await run()
    } catch (e) {
      setError(errorText(e))
    } finally {
      setBusy(false)
    }
  }
  return { busy, error, setError, submit: (e: FormEvent) => void submit(e) }
}

/** 登录前的页面：窗口正中一张卡片。 */
const Center = ({ children }: { children: ReactNode }) => (
  <main className="page grid min-h-svh place-items-center p-4"><Card className="w-full max-w-sm px-7 py-8"><div>{children}</div></Card></main>
)
const PageFoot = ({ children }: { children: ReactNode }) => <div className="mt-6">{children}</div>

const signIn = (token: string) => {
  clearQueries()
  setToken(token)
}

/** 单点登录回来时地址里带着一次性代码或失败原因；读到后立刻从地址栏和浏览历史里去掉。 */
function useSsoReturn(setError: (text: string) => void): boolean {
  const { page, query } = useRoute()
  const code = page === 'login' ? query.get('code') : null
  const failure = page === 'login' ? query.get('error') : null
  const [busy, setBusy] = useState(code !== null)
  const used = useRef('')
  useEffect(() => {
    const got = code ?? failure
    if (!got || used.current === got) return
    used.current = got
    history.replaceState(null, '', '#/overview')
    if (!code) {
      setError(failure ?? '')
      return
    }
    api('post', '/auth/oidc/exchange', { body: { code } })
      .then((result) => signIn(result.token))
      .catch((e: unknown) => setError(errorText(e)))
      .finally(() => setBusy(false))
  }, [code, failure, setError])
  return busy
}

export function LoginPage() {
  const [username, setUsername] = useState('admin')
  const [password, setPassword] = useState('')
  // 读不到登录方式时照常显示用户名密码：本地管理员始终可以登录
  const methods = useQuery('auth-methods', () => api('get', '/auth/methods'), 0).data
  const { busy: submitting, error, setError, submit } = useSubmit(async () => {
    signIn((await api('post', '/login', { body: { username, password } })).token)
  })
  const busy = useSsoReturn(setError) || submitting
  return (
    <Center>
      <form onSubmit={submit}>
        <h1 className="font-heading text-2xl font-semibold tracking-tight">登录 yaihub</h1>
        {methods?.oidc && (
          <>
            <a className={cn(buttonVariants({ variant: 'outline', size: 'lg' }), 'mt w-full')} href={`${API_PREFIX}/auth/oidc/login`}>{methods.oidc}</a>
            <p className="hint">或者用{methods.ldap ? '企业账号的用户名和密码，或' : ''}本地账号登录：</p>
          </>
        )}
        {methods?.ldap && !methods.oidc && <p className="hint">可以用企业账号（LDAP）或本地账号。</p>}
        <Field label="用户名">
          <Input value={username} autoComplete="username" required onChange={(e) => setUsername(e.target.value)} />
        </Field>
        <Field label="密码">
          <Input type="password" value={password} autoComplete="current-password" required onChange={(e) => setPassword(e.target.value)} />
        </Field>
        {error && <div role="alert"><Note status={BAD}>{error}</Note></div>}
        <Btn type="submit" kind="primary" className="mt-6 h-10 w-full" disabled={busy}>{busy && <Spinner />}登录</Btn>
        <p className="hint">首次登录用管理员账号 admin，初始密码在安装时生成。</p>
      </form>
    </Center>
  )
}

/** 和服务端的要求一致。 */
export const MIN_LENGTH = 10

export function PasswordForm({ onDone, onCancel }: { onDone?: () => void; onCancel?: () => void }) {
  const [oldPassword, setOld] = useState('')
  const [newPassword, setNew] = useState('')
  const [again, setAgain] = useState('')
  const { busy, error, submit } = useSubmit(async () => {
    if ([...newPassword].length < MIN_LENGTH) throw new Error(`新密码至少 ${MIN_LENGTH} 位。`)
    if (newPassword === oldPassword) throw new Error('新密码不能和当前密码相同。')
    if (newPassword !== again) throw new Error('两次输入的新密码不一样。')
    await api('post', '/me/password', { body: { oldPassword, newPassword } })
    toast('密码已修改')
    onDone?.()
  })
  // 弹窗里按钮固定在底部；单独一页时按钮占满一行
  const Foot = onCancel ? ModalFoot : PageFoot
  return (
    <form onSubmit={submit}>
      <Field label="当前密码">
        <Input type="password" autoComplete="current-password" required value={oldPassword} onChange={(e) => setOld(e.target.value)} />
      </Field>
      <Field label={`新密码（至少 ${MIN_LENGTH} 位）`}>
        <Input type="password" autoComplete="new-password" required value={newPassword} onChange={(e) => setNew(e.target.value)} />
      </Field>
      <Field label="再输入一次新密码">
        <Input type="password" autoComplete="new-password" required value={again} onChange={(e) => setAgain(e.target.value)} />
      </Field>
      {error && <div role="alert"><Note status={BAD}>{error}</Note></div>}
      <Foot>
        {onCancel && <Btn kind="ghost" onClick={onCancel}>取消</Btn>}
        <Btn type="submit" kind="primary" className={onCancel ? undefined : 'h-10 w-full'} disabled={busy}>{busy && <Spinner />}修改密码</Btn>
      </Foot>
    </form>
  )
}

/** 首次登录或管理员重置密码后，改完密码才能继续。 */
export function PasswordPage({ name }: { name: string }) {
  return (
    <Center>
      <h1 className="font-heading text-2xl font-semibold tracking-tight">先修改密码</h1>
      <p className="mt-2 text-muted-foreground">{name} 正在使用初始密码，修改后才能继续。</p>
      <PasswordForm />
      <button type="button" className="link small mt" onClick={() => setToken(null)}>用其他账号登录</button>
    </Center>
  )
}
