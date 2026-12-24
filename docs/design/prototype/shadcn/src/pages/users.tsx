import * as React from "react"
import { CheckIcon, CopyIcon, MinusIcon, PlusIcon, Trash2Icon } from "lucide-react"
import { toast } from "sonner"
import { FilterSearch, FilterSelect, PageBody, PageFill, PageHead, RowMenu, StatusBadge, Toolbar } from "@/components/common"
import { DataTable, type Column } from "@/components/data-table"
import { SettingsForm } from "@/components/settings-form"
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Avatar, AvatarFallback } from "@/components/ui/avatar"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Empty, EmptyHeader, EmptyTitle } from "@/components/ui/empty"
import { Field, FieldContent, FieldDescription, FieldGroup, FieldLabel, FieldLegend, FieldSet, FieldTitle } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { InputGroup, InputGroupAddon, InputGroupButton, InputGroupInput } from "@/components/ui/input-group"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import { Switch } from "@/components/ui/switch"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { useQuery } from "@/lib/router"
import { PageTabs } from "@/components/page-tabs"
import { ABILITIES, PROJECTS, ROLE_LABEL, ROLE_TEXT, secrets, users as INITIAL, type Role, type User } from "@/data"

const ROLES: Role[] = ["admin", "operator", "viewer"]
const ME = "admin"

export function UsersPage({ tab = "users" }: { tab?: string }) {
  const [users, setUsers] = React.useState(INITIAL)
  const [editing, setEditing] = React.useState<User | "new">()
  return (
    <>
      <PageHead title="用户与角色" description="谁能登录，能看到哪些项目，能做什么。" tabs={<PageTabs page="users" current={tab} items={[["users", "用户"], ["roles", "角色"], ["identity", "企业账号登录"]]} />}>
        {tab === "users" && <Button onClick={() => setEditing("new")}><PlusIcon data-icon="inline-start" />新建用户</Button>}
      </PageHead>
      {tab === "users" && <UserList users={users} onEdit={setEditing} onDelete={(name) => setUsers(users.filter((u) => u.name !== name))} />}
      {tab === "roles" && <Roles />}
      {tab === "identity" && <Identity />}
      {editing && (
        <UserDialog current={editing === "new" ? undefined : editing} taken={users.map((u) => u.name)} onClose={() => setEditing(undefined)} onSave={(u) => {
          setUsers(editing === "new" ? [u, ...users] : users.map((x) => (x.name === u.name ? u : x)))
          setEditing(undefined)
          toast.success(editing === "new" ? `已创建用户 ${u.name}` : "已保存")
        }} />
      )}
    </>
  )
}

function UserList({ users, onEdit, onDelete }: { users: User[]; onEdit: (u: User) => void; onDelete: (name: string) => void }) {
  const { params } = useQuery()
  const [removing, setRemoving] = React.useState<User>()
  const text = (params.get("q") ?? "").trim().toLowerCase()
  const role = params.get("role")
  const project = params.get("project")
  const rows = users.filter((u) => u.name.includes(text) && (!role || u.role === role) && (!project || u.role === "admin" || u.projects.includes(project)))
  const columns: Column<User>[] = [
    { key: "name", title: "用户", cell: (u) => (
      <div className="flex items-center gap-4">
        <Avatar className="size-9"><AvatarFallback>{u.name[0]?.toUpperCase()}</AvatarFallback></Avatar>
        <div className="flex flex-col">
          <span className="flex items-center gap-2 text-sm font-medium">{u.name}{u.name === ME && <Badge variant="secondary">你</Badge>}</span>
          <span className="text-[13px] text-muted-foreground">{u.source === "本地" ? "本地账号" : u.source}</span>
        </div>
      </div>
    ) },
    { key: "role", title: "角色", cell: (u) => ROLE_LABEL[u.role] },
    { key: "projects", title: "项目", cell: (u) => u.role === "admin" ? <span className="text-muted-foreground">全部</span> : u.projects.length ? <div className="flex gap-1.5">{u.projects.map((p) => <Badge key={p} variant="secondary">{p}</Badge>)}</div> : <span className="text-muted-foreground">没有加入项目</span> },
    { key: "state", title: "状态", cell: (u) => u.disabled ? <StatusBadge tone="off">已停用</StatusBadge> : u.mustChange ? <StatusBadge tone="warn">等待改密码</StatusBadge> : <StatusBadge tone="good">可用</StatusBadge> },
    { key: "login", title: "最近登录", className: "text-muted-foreground", cell: (u) => u.lastLogin ?? "从未登录" },
    { key: "created", title: "创建", className: "text-muted-foreground tabular-nums", cell: (u) => u.created },
    { key: "menu", title: <span className="sr-only">操作</span>, className: "w-16 text-right", cell: (u) => <RowMenu name={u.name} items={[["编辑", () => onEdit(u)]]} onDelete={u.name === ME ? undefined : () => setRemoving(u)} /> },
  ]
  return (
    <PageFill>
      <Toolbar>
        <FilterSearch label="搜索用户名" />
        <FilterSelect name="role" all="全部角色" options={ROLES.map((r) => ({ value: r, label: ROLE_LABEL[r] }))} />
        <FilterSelect name="project" all="全部项目" options={PROJECTS.map((p) => ({ value: p, label: p }))} />
      </Toolbar>
      <DataTable rows={rows} columns={columns} rowKey={(u) => u.name} unit="个用户" empty={{ title: "没有符合条件的用户", description: "换个关键字，或者选“全部角色”。" }} />
      <AlertDialog open={removing !== undefined} onOpenChange={(open) => !open && setRemoving(undefined)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除用户 {removing?.name}？</AlertDialogTitle>
            <AlertDialogDescription>这个用户会立刻退出登录。审计日志里的记录会保留。{removing && removing.source !== "本地" && "企业账号删除后，下次登录会重新创建。"}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction variant="destructive" onClick={() => {
              if (removing) onDelete(removing.name)
              setRemoving(undefined)
              toast.success("已删除")
            }}>删除</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </PageFill>
  )
}

function UserDialog({ current, taken, onClose, onSave }: { current?: User; taken: string[]; onClose: () => void; onSave: (u: User) => void }) {
  const [name, setName] = React.useState(current?.name ?? "")
  const [role, setRole] = React.useState<Role>(current?.role ?? "viewer")
  const [projects, setProjects] = React.useState(current?.projects ?? ["default"])
  const [password, setPassword] = React.useState("")
  const [disabled, setDisabled] = React.useState(current?.disabled ?? false)
  const self = current?.name === ME
  const external = current !== undefined && current.source !== "本地"
  const exists = !current && taken.includes(name.trim())
  const ready = name.trim() && !exists && (current ? true : password)
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent>
        <form className="contents" onSubmit={(e) => {
          e.preventDefault()
          if (ready) onSave({ source: "本地", created: "2026/12/24", mustChange: !current, ...current, name: name.trim(), role, projects: role === "admin" ? [] : projects, disabled })
        }}>
          <DialogHeader>
            <DialogTitle>{current ? `编辑 ${current.name}` : "新建用户"}</DialogTitle>
            <DialogDescription>{external ? "角色和密码由企业账号系统决定，这里只能停用或补充项目。" : current ? "修改后立即生效。" : "创建后，用户第一次登录时要改密码。"}</DialogDescription>
          </DialogHeader>
          <DialogBody><FieldGroup>
            {!current && (
              <Field data-invalid={exists || undefined}>
                <FieldLabel htmlFor="user-name">用户名</FieldLabel>
                <Input id="user-name" autoComplete="off" aria-invalid={exists || undefined} value={name} onChange={(e) => setName(e.target.value)} />
                {exists && <FieldDescription>已经有这个用户了。</FieldDescription>}
              </Field>
            )}
            <FieldSet>
              <FieldLegend variant="label">角色</FieldLegend>
              {self && <FieldDescription>不能修改自己的角色。</FieldDescription>}
              <RadioGroup value={role} disabled={self || external} onValueChange={(v) => setRole(v as Role)} className="gap-2.5">
                {ROLES.map((r) => (
                  <FieldLabel key={r} htmlFor={`role-${r}`}>
                    <Field orientation="horizontal" data-disabled={self || external || undefined}>
                      <FieldContent><FieldTitle>{ROLE_LABEL[r]}</FieldTitle><FieldDescription>{ROLE_TEXT[r]}</FieldDescription></FieldContent>
                      <RadioGroupItem value={r} id={`role-${r}`} />
                    </Field>
                  </FieldLabel>
                ))}
              </RadioGroup>
            </FieldSet>
            {role !== "admin" && (
              <FieldSet>
                <FieldLegend variant="label">所在的项目</FieldLegend>
                <FieldGroup data-slot="checkbox-group" className="flex-row flex-wrap gap-x-8!">
                  {PROJECTS.map((p) => (
                    <Field key={p} orientation="horizontal" className="w-auto">
                      <Checkbox id={`user-${p}`} checked={projects.includes(p)} onCheckedChange={(on) => setProjects(on ? [...projects, p] : projects.filter((x) => x !== p))} />
                      <FieldLabel htmlFor={`user-${p}`}>{p}</FieldLabel>
                    </Field>
                  ))}
                </FieldGroup>
              </FieldSet>
            )}
            {!external && (
              <Field>
                <FieldLabel htmlFor="user-password">{current ? "重置密码" : "初始密码"}</FieldLabel>
                <Input id="user-password" type="password" autoComplete="new-password" placeholder={current ? "留空不改" : undefined} value={password} onChange={(e) => setPassword(e.target.value)} />
              </Field>
            )}
            {current && !self && (
              <Field orientation="horizontal">
                <FieldContent><FieldLabel htmlFor="user-disabled">停用</FieldLabel><FieldDescription>不能登录，但保留账号。</FieldDescription></FieldContent>
                <Switch id="user-disabled" checked={disabled} onCheckedChange={setDisabled} />
              </Field>
            )}
          </FieldGroup></DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>取消</Button>
            <Button type="submit" disabled={!ready}>{current ? "保存" : "创建"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function Roles() {
  return (
    <PageBody><Card className="shrink-0 py-0">
      <Table>
        <TableHeader>
          <TableRow><TableHead>能做什么</TableHead>{ROLES.map((r) => <TableHead key={r} className="w-40 text-center">{ROLE_LABEL[r]}</TableHead>)}</TableRow>
        </TableHeader>
        <TableBody>
          {ABILITIES.map((a) => (
            <TableRow key={a.title}>
              <TableCell>{a.title}</TableCell>
              {ROLES.map((r) => (
                <TableCell key={r} className="text-center">
                  {a.roles.includes(r) ? <CheckIcon className="mx-auto size-4" aria-label="可以" /> : <MinusIcon className="mx-auto size-4 text-muted-foreground/50" aria-label="不可以" />}
                </TableCell>
              ))}
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </Card></PageBody>
  )
}

const secretOptions = (empty: string) => [{ value: "", label: empty }, ...secrets.filter((s) => s.type === "访问令牌" || s.type === "其他").map((s) => ({ value: s.name, label: s.name }))]

const CALLBACK = "https://yaihub.corp:8080/api/v1/auth/oidc/callback"

function OidcCheck({ dirty }: { dirty: boolean }) {
  return (
    <FieldGroup>
      <Field>
        <FieldLabel htmlFor="oidc-callback">回调地址</FieldLabel>
        <InputGroup>
          <InputGroupInput id="oidc-callback" readOnly value={CALLBACK} />
          <InputGroupAddon align="inline-end">
            <InputGroupButton size="icon-xs" aria-label="复制回调地址" onClick={() => void navigator.clipboard.writeText(CALLBACK).then(() => toast("已复制"), () => toast("浏览器不允许自动复制，请手动选中复制"))}><CopyIcon /></InputGroupButton>
          </InputGroupAddon>
        </InputGroup>
        <FieldDescription>把它登记到单点登录系统里。控制面设置了别的对外地址时，换掉前半部分。</FieldDescription>
      </Field>
      <Field orientation="horizontal">
        <Button type="button" variant="outline" disabled={dirty} onClick={() => toast("样板里不会真的去连接")}>检查能否连上</Button>
        {dirty && <FieldDescription>先保存，再检查。</FieldDescription>}
      </Field>
    </FieldGroup>
  )
}

function LdapCheck({ dirty }: { dirty: boolean }) {
  return (
    <Field>
      <FieldLabel htmlFor="ldap-who">试着查找一个用户</FieldLabel>
      <InputGroup>
        <InputGroupInput id="ldap-who" placeholder="用户名" />
        <InputGroupAddon align="inline-end"><InputGroupButton disabled={dirty} onClick={() => toast("样板里不会真的去连接")}>检查</InputGroupButton></InputGroupAddon>
      </InputGroup>
      {dirty && <FieldDescription>先保存，再检查。</FieldDescription>}
    </Field>
  )
}

function Identity() {
  const [rules, setRules] = React.useState([{ group: "ai-ops", role: "operator" as Role, projects: ["default", "speech"] }])
  return (
    <SettingsForm
        initial={{ oidc: true, issuer: "https://sso.corp/realms/main", title: "用公司账号登录", clientId: "yaihub", clientSecret: "", scopes: "", usernameClaim: "", groupsClaim: "", ldap: false, bindSecret: "", defaultRole: "" }}
        validate={(v) => (v.oidc && !(v.issuer && v.clientId) ? "启用单点登录要填发行方地址和客户端编号。" : v.ldap && !(v.url && v.baseDn) ? "启用 LDAP 要填地址和搜索起点。" : undefined)}
        sections={[
          {
            title: "单点登录（OIDC）",
            description: "跳转到公司的登录页，登录后回来。",
            fields: [
              { key: "oidc", label: "启用单点登录", kind: "switch" },
              { key: "issuer", when: "oidc", label: "发行方地址（issuer）", placeholder: "https://sso.corp/realms/main" },
              { key: "clientId", when: "oidc", label: "客户端编号（client_id）", placeholder: "yaihub" },
              { key: "clientSecret", when: "oidc", label: "客户端密钥的凭据", kind: "select", options: secretOptions("公共客户端，不需要") },
              { key: "title", when: "oidc", label: "登录按钮上的文字", placeholder: "用公司账号登录" },
              { key: "scopes", when: "oidc", label: "权限范围", placeholder: "openid profile email", hint: "用空格分隔。" },
              { key: "usernameClaim", when: "oidc", label: "用户名取自哪个字段", placeholder: "preferred_username" },
              { key: "groupsClaim", when: "oidc", label: "用户组取自哪个字段", placeholder: "groups" },
            ],
            footer: (v, dirty) => v.oidc === true && <OidcCheck dirty={dirty} />,
          },
          {
            title: "LDAP",
            description: "在 yaihub 的登录页直接输入企业账号的用户名和密码。",
            fields: [
              { key: "ldap", label: "启用 LDAP", kind: "switch" },
              { key: "url", when: "ldap", label: "地址", placeholder: "ldaps://ldap.corp:636", hint: "ldap:// 开头的地址会先升级到 TLS，对方不支持时不登录。" },
              { key: "baseDn", when: "ldap", label: "从哪里开始找用户", placeholder: "ou=people,dc=corp,dc=com" },
              { key: "bindDn", when: "ldap", label: "查找用的账号（DN）", placeholder: "cn=reader,dc=corp,dc=com" },
              { key: "bindSecret", when: "ldap", label: "查找账号的密码（凭据）", kind: "select", options: secretOptions("不设置") },
              { key: "userFilter", when: "ldap", label: "用户过滤条件", placeholder: "(&(objectClass=person)(uid={username}))" },
              { key: "usernameAttribute", when: "ldap", label: "用户名属性", placeholder: "uid" },
              { key: "groupAttribute", when: "ldap", label: "用户条目上的用户组属性", placeholder: "memberOf" },
              { key: "groupBaseDn", when: "ldap", label: "在哪里查用户组（可选）", placeholder: "没有 memberOf 时填" },
              { key: "groupFilter", when: "ldap", label: "用户组过滤条件", placeholder: "(member={dn})" },
            ],
            footer: (v, dirty) => v.ldap === true && <LdapCheck dirty={dirty} />,
          },
          {
            title: "没有匹配任何用户组时",
            description: "本地管理员账号始终可以登录，用来在企业账号出问题时进来修。",
            fields: [{ key: "defaultRole", label: "怎么处理", kind: "select", options: [{ value: "", label: "不允许登录" }, { value: "viewer", label: "允许，角色是只读" }, { value: "operator", label: "允许，角色是运维" }] }],
          },
        ]}
      >
      <Card className="gap-0 pb-0">
        <CardHeader className="pb-4">
          <CardTitle className="font-semibold">用户组映射</CardTitle>
          <CardDescription>每次登录时按这里更新角色和项目。匹配多个用户组时，取权限最高的角色。</CardDescription>
          <CardAction><Button type="button" variant="outline" size="sm" onClick={() => toast("样板里没有做添加映射")}><PlusIcon data-icon="inline-start" />添加</Button></CardAction>
        </CardHeader>
        <CardContent className="border-t px-0">
          <Table>
            <TableHeader><TableRow><TableHead>用户组</TableHead><TableHead>角色</TableHead><TableHead>项目</TableHead><TableHead><span className="sr-only">操作</span></TableHead></TableRow></TableHeader>
            <TableBody>
              {rules.map((r) => (
                <TableRow key={r.group}>
                  <TableCell className="font-medium">{r.group}</TableCell><TableCell>{ROLE_LABEL[r.role]}</TableCell>
                  <TableCell><div className="flex gap-1">{r.projects.map((p) => <Badge key={p} variant="secondary">{p}</Badge>)}</div></TableCell>
                  <TableCell className="text-right"><Button type="button" variant="ghost" size="icon-sm" aria-label={`移除 ${r.group}`} onClick={() => setRules(rules.filter((x) => x !== r))}><Trash2Icon /></Button></TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
          {rules.length === 0 && <Empty><EmptyHeader><EmptyTitle>还没有映射</EmptyTitle></EmptyHeader></Empty>}
        </CardContent>
      </Card>
    </SettingsForm>
  )
}
