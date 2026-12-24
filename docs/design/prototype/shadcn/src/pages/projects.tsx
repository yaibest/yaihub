import * as React from "react"
import { PlusIcon, SearchIcon } from "lucide-react"
import { toast } from "sonner"
import { PageFill, PageHead, RowMenu } from "@/components/common"
import { DataTable, type Column } from "@/components/data-table"
import { Avatar, AvatarFallback } from "@/components/ui/avatar"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Field, FieldDescription, FieldGroup, FieldLabel, FieldLegend, FieldSet } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { InputGroup, InputGroupAddon, InputGroupInput, InputGroupText } from "@/components/ui/input-group"
import { Progress } from "@/components/ui/progress"
import { POOLS, projects as INITIAL, ROLE_LABEL, users, type Project } from "@/data"

const EMPTY: Project = { name: "", description: "", quota: "", used: 0, pools: [], rpm: "", tpm: "", inflight: "", sessions: "" }
const LIMITS = [["rpm", "每分钟请求数", "次"], ["tpm", "每分钟 token 数", "个"], ["inflight", "在途请求数", "个"], ["sessions", "实时会话数", "个"]] as const
const people = users.filter((u) => u.role !== "admin")
const membersOf = (project: string) => people.filter((u) => u.projects.includes(project)).map((u) => u.name)

export function ProjectsPage() {
  const [projects, setProjects] = React.useState(INITIAL)
  const [members, setMembers] = React.useState<Record<string, string[]>>(() => Object.fromEntries(INITIAL.map((p) => [p.name, membersOf(p.name)])))
  const [editing, setEditing] = React.useState<Project | "new">()
  const columns: Column<Project>[] = [
    { key: "name", title: "项目", cell: (p) => (
      <div className="flex flex-col"><button type="button" className="w-fit rounded-sm text-sm font-medium outline-none hover:underline focus-visible:ring-3 focus-visible:ring-ring/50" onClick={() => setEditing(p)}>{p.name}</button><span className="text-[13px] text-muted-foreground">{p.description}</span></div>
    ) },
    { key: "quota", title: "加速卡", cell: (p) => p.quota ? (
      <div className="flex w-52 items-center gap-3"><Progress value={(p.used / Number(p.quota)) * 100} aria-label={`用了 ${p.used} 张，配额 ${p.quota} 张`} className="flex-1" /><span className="tabular-nums">{p.used} / {p.quota} 张</span></div>
    ) : <span className="tabular-nums">{p.used} 张 <span className="text-muted-foreground">不限额</span></span> },
    { key: "pools", title: "资源池", cell: (p) => p.pools.length ? <div className="flex gap-1.5">{p.pools.map((x) => <Badge key={x} variant="secondary">{x}</Badge>)}</div> : <span className="text-muted-foreground">不限</span> },
    { key: "limits", title: "调用限额", cell: (p) => LIMITS.filter(([k]) => p[k]).map(([k, label]) => `${label} ${Number(p[k]).toLocaleString()}`).join("，") || <span className="text-muted-foreground">不限</span> },
    { key: "members", title: "成员", className: "tabular-nums", cell: (p) => `${members[p.name]?.length ?? 0} 人` },
    { key: "menu", title: <span className="sr-only">操作</span>, className: "w-16 text-right", cell: (p) => <RowMenu name={p.name} items={[["编辑", () => setEditing(p)]]} onDelete={p.name === "default" ? undefined : () => toast("样板里没有做“删除项目”")} /> },
  ]
  return (
    <>
      <PageHead title="项目" description="把部署、密钥和用量按团队分开，并限制各自能用多少卡。">
        <Button onClick={() => setEditing("new")}><PlusIcon data-icon="inline-start" />新建项目</Button>
      </PageHead>
      <PageFill><DataTable rows={projects} columns={columns} rowKey={(p) => p.name} unit="个项目" empty={{ title: "还没有项目" }} /></PageFill>
      {editing && (
        <ProjectDialog current={editing === "new" ? undefined : editing} joined={editing === "new" ? [] : (members[editing.name] ?? [])} taken={projects.map((p) => p.name)} onClose={() => setEditing(undefined)} onSave={(p, joined) => {
          setProjects(editing === "new" ? [...projects, p] : projects.map((x) => (x.name === p.name ? p : x)))
          setMembers({ ...members, [p.name]: joined })
          setEditing(undefined)
          toast.success(editing === "new" ? `已创建项目 ${p.name}` : "已保存")
        }} />
      )}
    </>
  )
}

/** 大弹窗：左边填表，右边选成员，两边各自滚动。 */
function ProjectDialog({ current, joined, taken, onClose, onSave }: { current?: Project; joined: string[]; taken: string[]; onClose: () => void; onSave: (p: Project, joined: string[]) => void }) {
  const [p, setP] = React.useState(current ?? EMPTY)
  const [picked, setPicked] = React.useState(joined)
  const [text, setText] = React.useState("")
  const name = p.name.trim()
  const exists = !current && taken.includes(name)
  const set = (patch: Partial<Project>) => setP({ ...p, ...patch })
  const shown = people.filter((u) => u.name.includes(text.trim().toLowerCase()))
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent size="lg">
        <form className="contents" onSubmit={(e) => {
          e.preventDefault()
          if (name && !exists) onSave({ ...p, name }, picked)
        }}>
          <DialogHeader className="border-b">
            <DialogTitle>{current ? `编辑项目 ${current.name}` : "新建项目"}</DialogTitle>
            <DialogDescription>限额留空就是不限。</DialogDescription>
          </DialogHeader>
          <div className="min-h-0 flex-1 overflow-y-auto md:grid md:h-[34rem] md:grid-cols-[minmax(0,1fr)_21rem] md:grid-rows-[minmax(0,1fr)] md:overflow-hidden">
            <FieldGroup className="px-6 py-6 sm:px-8 md:overflow-y-auto">
              {!current && (
                <Field data-invalid={exists || undefined}>
                  <FieldLabel htmlFor="project-name">名字</FieldLabel>
                  <Input id="project-name" autoComplete="off" aria-invalid={exists || undefined} value={p.name} onChange={(e) => set({ name: e.target.value })} />
                  <FieldDescription>{exists ? "已经有这个项目了。" : "创建后不能修改。"}</FieldDescription>
                </Field>
              )}
              <Field><FieldLabel htmlFor="project-description">说明</FieldLabel><Input id="project-description" value={p.description} onChange={(e) => set({ description: e.target.value })} /></Field>
              <NumberField id="quota" label="最多用几张加速卡" unit="张" value={p.quota} onChange={(quota) => set({ quota })} />
              <FieldSet>
                <FieldLegend variant="label">只能用这些资源池</FieldLegend>
                <FieldDescription>不选就是都能用。</FieldDescription>
                <FieldGroup data-slot="checkbox-group" className="flex-row flex-wrap gap-x-8!">
                  {POOLS.map((x) => (
                    <Field key={x} orientation="horizontal" className="w-auto">
                      <Checkbox id={`pool-${x}`} checked={p.pools.includes(x)} onCheckedChange={(on) => set({ pools: on ? [...p.pools, x] : p.pools.filter((y) => y !== x) })} /><FieldLabel htmlFor={`pool-${x}`}>{x}</FieldLabel>
                    </Field>
                  ))}
                </FieldGroup>
              </FieldSet>
              <FieldSet>
                <FieldLegend variant="label">调用限额</FieldLegend>
                <FieldDescription>项目里全部 API 密钥合起来算。</FieldDescription>
                <FieldGroup className="grid gap-5 sm:grid-cols-2">{LIMITS.map(([key, label, unit]) => <NumberField key={key} id={key} label={label} unit={unit} value={p[key]} onChange={(v) => set({ [key]: v })} />)}</FieldGroup>
              </FieldSet>
            </FieldGroup>
            <div className="flex min-h-0 flex-col border-t bg-muted/50 md:border-t-0 md:border-l">
              <div className="flex shrink-0 flex-col gap-3 px-6 pt-6 pb-3">
                <div className="flex items-baseline justify-between"><h3 className="font-medium">成员</h3><span className="text-[13px] text-muted-foreground tabular-nums">已选 {picked.length} / {people.length}</span></div>
                <InputGroup><InputGroupInput aria-label="搜索成员" placeholder="搜索用户名" value={text} onChange={(e) => setText(e.target.value)} onKeyDown={(e) => e.key === "Enter" && e.preventDefault()} /><InputGroupAddon><SearchIcon /></InputGroupAddon></InputGroup>
              </div>
              <ul className="px-3 pb-3 max-md:max-h-72 max-md:overflow-y-auto md:min-h-0 md:flex-1 md:overflow-y-auto">
                {shown.map((u) => (
                  <li key={u.name}>
                    <label htmlFor={`member-${u.name}`} className="flex items-center gap-3 rounded-lg px-3 py-2 hover:bg-accent">
                      <Checkbox id={`member-${u.name}`} checked={picked.includes(u.name)} onCheckedChange={(on) => setPicked(on ? [...picked, u.name] : picked.filter((x) => x !== u.name))} />
                      <Avatar className="size-7"><AvatarFallback className="text-xs">{u.name[0]?.toUpperCase()}</AvatarFallback></Avatar>
                      <span className="min-w-0 flex-1 truncate">{u.name}</span><span className="text-[13px] text-muted-foreground">{ROLE_LABEL[u.role]}</span>
                    </label>
                  </li>
                ))}
                {shown.length === 0 && <li className="px-3 py-6 text-center text-muted-foreground">没有找到</li>}
              </ul>
            </div>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>取消</Button>
            <Button type="submit" disabled={!name || exists}>{current ? "保存" : "创建"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function NumberField({ id, label, unit, value, onChange }: { id: string; label: string; unit: string; value: string; onChange: (v: string) => void }) {
  return (
    <Field>
      <FieldLabel htmlFor={`project-${id}`}>{label}</FieldLabel>
      <InputGroup><InputGroupInput id={`project-${id}`} type="number" min={0} placeholder="不限" value={value} onChange={(e) => onChange(e.target.value)} /><InputGroupAddon align="inline-end"><InputGroupText>{unit}</InputGroupText></InputGroupAddon></InputGroup>
    </Field>
  )
}
