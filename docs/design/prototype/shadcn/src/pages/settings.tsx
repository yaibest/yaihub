import * as React from "react"
import { PlusIcon } from "lucide-react"
import { toast } from "sonner"
import { PageBody, PageFill, PageHead, RowMenu, SimpleSelect, StatusBadge } from "@/components/common"
import { DataTable, type Column } from "@/components/data-table"
import { PageTabs } from "@/components/page-tabs"
import { SettingsForm } from "@/components/settings-form"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Field, FieldDescription, FieldGroup, FieldLabel, FieldLegend, FieldSet } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { PROJECTS, secrets } from "@/data"

const soon = (what: string) => () => toast(`样板里没有做“${what}”`)
const pick = (empty: string, ...types: string[]) => [{ value: "", label: empty }, ...secrets.filter((s) => types.includes(s.type)).map((s) => ({ value: s.name, label: s.name }))]

export function SettingsPage({ tab = "platform" }: { tab?: string }) {
  return (
    <>
      <PageHead title="系统设置" description="对整个平台生效，只有管理员能修改。" tabs={<PageTabs page="settings" current={tab} items={[["platform", "平台"], ["environment", "环境配置"], ["secrets", "凭据"], ["delivery", "通知与外送"]]} />}>
        {tab === "secrets" && <Button onClick={soon("新建凭据")}><PlusIcon data-icon="inline-start" />新建凭据</Button>}
      </PageHead>
      {tab === "platform" && <Platform />}
      {tab === "environment" && <Environment />}
      {tab === "secrets" && <Secrets />}
      {tab === "delivery" && <Delivery />}
    </>
  )
}

const Platform = () => (
  <SettingsForm
    key="platform"
    initial={{ gatewayAddress: "https://ai.corp:8000", gatewaySources: "", migrate: "120", downloads: "2", shared: "", reserve: "", safety: "", audit: "200", shape: "7", catalogUrl: "https://catalog.corp/engines", catalogKey: "MCowBQYDK2VwAyEA" }}
    validate={(v) => (Boolean(v.catalogUrl) !== Boolean(v.catalogKey) ? "远程引擎目录的地址和公钥要一起填。" : undefined)}
    sections={[
      { title: "网关", description: "调用方从哪里访问，副本端口对谁开放。", fields: [
        { key: "gatewayAddress", label: "调用方访问网关的地址", placeholder: "https://ai.example.corp:8000", hint: "用在示例代码里。" },
        { key: "gatewaySources", label: "额外允许访问副本端口的来源", kind: "lines", placeholder: "10.0.9.0/24", hint: "每行一个。节点防火墙默认只放行网关。" },
      ] },
      { title: "故障与下载", fields: [
        { key: "migrate", label: "节点失联多久后迁移", kind: "number", unit: "秒", placeholder: "120" },
        { key: "downloads", label: "同一模型同时下载的节点数", kind: "number", unit: "台", placeholder: "2" },
      ] },
      { title: "调度与容量", description: "留空时使用输入框里灰色的默认值。", fields: [
        { key: "shared", label: "一张卡上显存预算之和的上限", kind: "number", unit: "%", placeholder: "95", hint: "用于共享一张卡的副本。" },
        { key: "reserve", label: "为等待中的副本预留加速卡多久", kind: "number", unit: "分钟", placeholder: "30", hint: "防止小副本一直插队，让大副本等不到卡。" },
        { key: "safety", label: "扩容建议按安全容量的多少计算", kind: "number", unit: "%", placeholder: "80" },
      ] },
      { title: "数据保留", fields: [
        { key: "audit", label: "审计日志", kind: "number", unit: "天", placeholder: "200" },
        { key: "shape", label: "流量形状", kind: "number", unit: "天", placeholder: "7" },
      ] },
      { title: "远程引擎目录", description: "从这里获取新的引擎版本。留空为关闭。", fields: [
        { key: "catalogUrl", label: "地址", placeholder: "https://…" },
        { key: "catalogKey", label: "签名公钥（Ed25519，base64）", hint: "没有公钥无法核对签名，所以要和地址一起填。" },
      ] },
    ]}
  />
)

const Environment = () => (
  <SettingsForm
    key="environment"
    initial={{ hfToken: "hf-token", msToken: "", rewrites: "docker.io/vllm=harbor.corp/vllm", registries: ["harbor"], ca: "corp-ca", rdma: "", high: "85", low: "75", offline: false }}
    sections={[
      { title: "模型源", description: "全局配置对全部节点生效，资源池、节点和部署可以逐层覆盖。", fields: [
        { key: "hfEndpoint", label: "Hugging Face 镜像站", placeholder: "https://huggingface.co" },
        { key: "hfToken", label: "Hugging Face 访问令牌", kind: "select", options: pick("不设置", "访问令牌") },
        { key: "msEndpoint", label: "ModelScope 镜像站", placeholder: "https://modelscope.cn", hint: "使用第三方镜像站时，只能用它自己提供的 sha256 校验，无法证明文件和官方一致。" },
        { key: "msToken", label: "ModelScope 访问令牌", kind: "select", options: pick("不设置", "访问令牌") },
        { key: "sharedDirs", label: "共享目录", kind: "lines", placeholder: "/mnt/models", hint: "每行一个绝对路径。" },
      ] },
      { title: "镜像仓库", fields: [
        { key: "rewrites", label: "镜像地址改写", kind: "lines", placeholder: "docker.io/vllm=harbor.corp/vllm", hint: "每行一个，写成“原地址=新地址”。" },
        { key: "registries", label: "镜像仓库凭据", kind: "checks", options: ["harbor"] },
      ] },
      { title: "网络", fields: [
        { key: "httpProxy", label: "HTTP 代理", placeholder: "http://proxy.corp:3128" },
        { key: "httpsProxy", label: "HTTPS 代理", placeholder: "http://proxy.corp:3128" },
        { key: "noProxy", label: "不走代理的地址", placeholder: "10.0.0.0/8,.corp" },
        { key: "ca", label: "内部 CA 证书", kind: "select", options: pick("不设置", "CA 证书") },
        { key: "replicaPorts", label: "副本推理端口", placeholder: "20000-24999" },
        { key: "distPorts", label: "副本分布式通信端口", placeholder: "25000-29999" },
      ] },
      { title: "多机通信", description: "只影响跨节点的副本。", fields: [
        { key: "comm", label: "通信网卡名", placeholder: "默认用数据面地址所在的网卡" },
        { key: "rdma", label: "RDMA", kind: "select", options: [{ value: "", label: "有 RDMA 网卡就用" }, { value: "on", label: "打开" }, { value: "off", label: "关闭" }] },
        { key: "gid", label: "RoCE 的 GID 编号", placeholder: "由通信库选择" },
        { key: "commImage", label: "验收时测试通信的镜像", placeholder: "沿用内置镜像" },
        { key: "rdmaDevices", label: "RDMA 设备名", kind: "lines", placeholder: "mlx5_0", hint: "每行一个，留空为全部。" },
      ] },
      { title: "下载与模型缓存", fields: [
        { key: "limit", label: "下载限速", kind: "number", unit: "MB/秒", placeholder: "0", hint: "0 为不限。" },
        { key: "standby", label: "热备缓存份数", kind: "number", unit: "份", placeholder: "1" },
        { key: "high", label: "磁盘高水位", kind: "number", unit: "%", placeholder: "85" },
        { key: "low", label: "磁盘低水位", kind: "number", unit: "%", placeholder: "75" },
        { key: "allowHosts", label: "额外允许的下载域名", kind: "lines", placeholder: "cdn-lfs.example.com", hint: "每行一个。" },
      ] },
      { title: "引擎容器", fields: [
        { key: "env", label: "默认环境变量", kind: "lines", placeholder: "TZ=Asia/Shanghai", hint: "每行一个，写成“名字=值”。" },
        { key: "pip", label: "Python 包的安装源", placeholder: "https://pypi.org/simple" },
        { key: "offline", label: "离线运行", kind: "switch", hint: "引擎容器不尝试联网取文件。" },
      ] },
    ]}
  />
)

type Secret = (typeof secrets)[number]
const SECRET_COLUMNS: Column<Secret>[] = [
  { key: "name", title: "名字", className: "text-sm font-medium", cell: (s) => s.name },
  { key: "project", title: "项目", cell: (s) => s.project },
  { key: "type", title: "类型", cell: (s) => <Badge variant="secondary">{s.type}</Badge> },
  { key: "target", title: "用于", className: "text-muted-foreground", cell: (s) => s.target },
  { key: "updated", title: "更新", className: "text-muted-foreground", cell: (s) => s.updated },
  { key: "menu", title: <span className="sr-only">操作</span>, className: "w-16 text-right", cell: (s) => <RowMenu name={s.name} items={[["轮换", soon("轮换凭据")]]} onDelete={soon("删除凭据")} /> },
]

const Secrets = () => (
  <PageFill>
    <p className="text-sm text-muted-foreground">加密保存，按名字引用。值只能写入，不能再读出来。</p>
    <DataTable rows={secrets} columns={SECRET_COLUMNS} rowKey={(s) => s.name} unit="个凭据" empty={{ title: "还没有凭据" }} />
  </PageFill>
)

type Channel = { name: string; type: string; level: string; secret: string; url?: string; projects?: string[] }
const CHANNEL_TYPES = ["企业微信机器人", "钉钉机器人", "飞书机器人", "邮件", "Webhook（JSON）"]
const LEVELS = ["信息", "注意", "严重", "紧急"]
const same = (list: string[]) => list.map((x) => ({ value: x, label: x }))

function Delivery() {
  const [channels, setChannels] = React.useState<Channel[]>([
    { name: "值班群", type: "企业微信机器人", level: "严重", secret: "alert-hook" },
    { name: "工单", type: "Webhook（JSON）", level: "注意", secret: "alert-hook", url: "https://hooks.corp/yaihub" },
  ])
  const [editing, setEditing] = React.useState<number>()
  const current = editing === undefined ? undefined : channels[editing]
  return (
    <PageBody>
      <Card className="shrink-0 gap-0 pb-0">
        <CardHeader className="pb-4">
          <CardTitle className="font-semibold">推送渠道</CardTitle>
          <CardDescription>达到级别的事件会发到这里。发不出去会重试，最多 10 次。</CardDescription>
          <CardAction><Button variant="outline" size="sm" onClick={soon("添加渠道")}><PlusIcon data-icon="inline-start" />添加</Button></CardAction>
        </CardHeader>
        <CardContent className="border-t px-0">
          <Table>
            <TableHeader><TableRow><TableHead>名字</TableHead><TableHead>类型</TableHead><TableHead>最低级别</TableHead><TableHead>状态</TableHead><TableHead><span className="sr-only">操作</span></TableHead></TableRow></TableHeader>
            <TableBody>
              {channels.map((c, i) => (
                <TableRow key={c.name}>
                  <TableCell className="font-medium">{c.name}</TableCell><TableCell>{c.type}</TableCell><TableCell>{c.level}</TableCell><TableCell><StatusBadge tone="good">正常</StatusBadge></TableCell>
                  <TableCell className="text-right"><RowMenu name={c.name} items={[["编辑", () => setEditing(i)]]} onDelete={soon("删除渠道")} /></TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </CardContent>
      </Card>
      <Card className="shrink-0 gap-0 pb-0">
        <CardHeader className="pb-4">
          <CardTitle className="font-semibold">日志外送</CardTitle>
          <CardDescription>从添加的时刻开始外送。对方恢复后，会从断开的地方继续。</CardDescription>
          <CardAction><Button variant="outline" size="sm" onClick={soon("添加外送目标")}><PlusIcon data-icon="inline-start" />添加</Button></CardAction>
        </CardHeader>
        <CardContent className="border-t px-0">
          <Table>
            <TableHeader><TableRow><TableHead>名字</TableHead><TableHead>类型</TableHead><TableHead>地址</TableHead><TableHead>内容</TableHead><TableHead>状态</TableHead><TableHead><span className="sr-only">操作</span></TableHead></TableRow></TableHeader>
            <TableBody>
              <TableRow>
                <TableCell className="font-medium">公司日志</TableCell><TableCell>Loki</TableCell><TableCell className="text-muted-foreground">https://loki.corp:3100</TableCell>
                <TableCell><div className="flex gap-1.5"><Badge variant="secondary">事件</Badge><Badge variant="secondary">审计日志</Badge></div></TableCell>
                <TableCell><StatusBadge tone="good">正常</StatusBadge></TableCell>
                <TableCell className="text-right"><RowMenu name="公司日志" items={[["编辑", soon("编辑外送目标")]]} onDelete={soon("删除外送目标")} /></TableCell>
              </TableRow>
            </TableBody>
          </Table>
        </CardContent>
      </Card>
      {current && (
        <ChannelSheet key={current.name} current={current} onClose={() => setEditing(undefined)} onSave={(next) => {
          setChannels(channels.map((c, i) => (i === editing ? next : c)))
          setEditing(undefined)
          toast.success("已保存")
        }} />
      )}
    </PageBody>
  )
}

function ChannelSheet({ current, onClose, onSave }: { current: Channel; onClose: () => void; onSave: (c: Channel) => void }) {
  const [c, setC] = React.useState(current)
  const hook = c.type.startsWith("Webhook")
  return (
    <Sheet open onOpenChange={(open) => !open && onClose()}>
      <SheetContent>
        <SheetHeader>
          <SheetTitle>编辑推送渠道</SheetTitle>
          <SheetDescription>保存后，可以发一条测试消息确认能收到。</SheetDescription>
        </SheetHeader>
        <FieldGroup className="min-h-0 flex-1 overflow-y-auto px-8 pt-1 pb-8">
          <Field><FieldLabel htmlFor="channel-name">名字</FieldLabel><Input id="channel-name" value={c.name} onChange={(e) => setC({ ...c, name: e.target.value })} /></Field>
          <Field><FieldLabel htmlFor="channel-type">类型</FieldLabel><SimpleSelect id="channel-type" value={c.type} options={same(CHANNEL_TYPES)} onChange={(type) => setC({ ...c, type })} /></Field>
          <Field><FieldLabel htmlFor="channel-level">最低级别</FieldLabel><SimpleSelect id="channel-level" value={c.level} options={same(LEVELS)} onChange={(level) => setC({ ...c, level })} /></Field>
          {hook && <Field><FieldLabel htmlFor="channel-url">地址</FieldLabel><Input id="channel-url" value={c.url ?? ""} placeholder="https://" onChange={(e) => setC({ ...c, url: e.target.value })} /></Field>}
          <Field>
            <FieldLabel htmlFor="channel-secret">{hook ? "Authorization 头的凭据" : "存放机器人地址的凭据"}</FieldLabel>
            <SimpleSelect id="channel-secret" value={c.secret} options={pick("请选择", "访问令牌", "其他")} onChange={(secret) => setC({ ...c, secret })} />
            {!hook && <FieldDescription>机器人地址里带着密钥，所以要先存成“其他”类型的凭据，再在这里选。</FieldDescription>}
          </Field>
          <FieldSet>
            <FieldLegend variant="label">只推送这些项目的事件</FieldLegend>
            <FieldDescription>不选为全部，包括集群事件。</FieldDescription>
            <FieldGroup data-slot="checkbox-group">
              {PROJECTS.map((p) => (
                <Field key={p} orientation="horizontal">
                  <Checkbox id={`channel-${p}`} checked={c.projects?.includes(p) ?? false} onCheckedChange={(on) => setC({ ...c, projects: on ? [...(c.projects ?? []), p] : c.projects?.filter((x) => x !== p) })} />
                  <FieldLabel htmlFor={`channel-${p}`}>{p}</FieldLabel>
                </Field>
              ))}
            </FieldGroup>
          </FieldSet>
        </FieldGroup>
        <SheetFooter>
          <Button disabled={!c.name.trim()} onClick={() => onSave({ ...c, name: c.name.trim() })}>保存</Button>
          <Button variant="outline" onClick={soon("测试消息")}>发一条测试消息</Button>
        </SheetFooter>
      </SheetContent>
    </Sheet>
  )
}
