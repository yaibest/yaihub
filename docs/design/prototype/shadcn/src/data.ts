// 假数据，和 web/console/mock/data.ts 里的一致。
export type Tone = "good" | "warn" | "critical" | "busy" | "idle" | "off"
export type Deployment = {
  name: string; model: string; project: string; kind: string; engine: string; version: string; layout: string
  ready: number; total: number; warm?: string; state: string; tone: Tone; note?: string; headroom?: number; services: string[]
}
export const deployments: Deployment[] = [
  { name: "qwen4-35b-a3b", model: "Qwen/Qwen4-35B-A3B", project: "default", kind: "对话", engine: "sglang", version: "v1.0.1", layout: "2 张卡", ready: 2, total: 2, state: "运行中", tone: "good", note: "接近上限：排队请求持续大于 0 已超过 1 分钟，KV 缓存使用率 93%。", headroom: 12, services: ["qwen4", "chat-default"] },
  { name: "glm-5.3-flash", model: "zai-org/GLM-5.3-Flash", project: "default", kind: "对话", engine: "vllm", version: "v0.35.0", layout: "4 张卡", ready: 1, total: 2, state: "部分可用", tone: "warn", note: "副本 #2 启动失败：显存不足。", services: ["glm-5.3-flash"] },
  { name: "qwen3.8-27b", model: "Qwen/Qwen3.8-27B", project: "default", kind: "对话", engine: "vllm", version: "v0.35.0", layout: "1 张卡", ready: 2, total: 2, state: "更新中", tone: "busy", services: ["chat-default"] },
  { name: "qwen3-asr-1.7b", model: "Qwen/Qwen3-ASR-1.7B", project: "speech", kind: "语音识别", engine: "vllm", version: "v0.35.0", layout: "1 张卡", ready: 2, total: 2, warm: "温备 1 / 1", state: "运行中", tone: "good", headroom: 64, services: ["asr"] },
  { name: "qwen3-tts-1.7b", model: "Qwen/Qwen3-TTS-1.7B", project: "speech", kind: "语音合成", engine: "vllm-omni", version: "v0.12.0", layout: "共享（12Gi）", ready: 1, total: 1, state: "运行中", tone: "good", services: ["tts"] },
  { name: "qwen3-embedding-8b", model: "Qwen/Qwen3-Embedding-8B", project: "default", kind: "向量", engine: "vllm", version: "v0.34.0", layout: "1 张卡", ready: 1, total: 1, state: "更新中", tone: "busy", services: ["embed"] },
  { name: "deepseek-r1", model: "deepseek-ai/DeepSeek-R1", project: "default", kind: "对话", engine: "vllm", version: "v0.35.0", layout: "8 张卡", ready: 0, total: 1, state: "等待资源", tone: "idle", note: "没有节点同时空闲 8 张卡。", services: [] },
  { name: "private-model-v2", model: "/mnt/models/private-model-v2", project: "default", kind: "未识别", engine: "custom", version: "1.2", layout: "1 张卡", ready: 0, total: 1, state: "失败", tone: "critical", note: "副本 #1 启动失败：未归类，请查看日志里最后一段报错。", services: [] },
]

export type Role = "admin" | "operator" | "viewer"
export const ROLE_LABEL: Record<Role, string> = { admin: "管理员", operator: "运维", viewer: "只读" }
export const ROLE_TEXT: Record<Role, string> = {
  admin: "全部操作和全部项目。",
  operator: "管理自己项目里的对象，以及模型和引擎；可以封锁、排空、维护节点。",
  viewer: "只能查看自己项目里的对象，可以做连通性检查。",
}
export type User = { name: string; source: string; role: Role; projects: string[]; disabled?: boolean; mustChange?: boolean; lastLogin?: string; created: string }
const NAMED: User[] = [
  { name: "admin", source: "本地", role: "admin", projects: [], lastLogin: "5 分钟前", created: "2026/11/13" },
  { name: "zhang", source: "本地", role: "operator", projects: ["default", "speech"], lastLogin: "2 小时前", created: "2026/12/03" },
  { name: "viewer", source: "本地", role: "viewer", projects: ["default"], lastLogin: "1 天前", created: "2026/12/13" },
  { name: "newcomer", source: "本地", role: "operator", projects: ["default"], mustChange: true, created: "2026/12/23" },
  { name: "wang", source: "LDAP", role: "viewer", projects: ["speech"], disabled: true, lastLogin: "15 天前", created: "2026/11/18" },
]
const MORE = "chenyu liuyang zhaomin sunhao zhouqi wuting zhengkai fengjie hanxue yangfan zhuling qinshu xujian heyan lvbo shiyu zhangwei kongqian caorui yanli huaxin jinpeng weina taoran jiangyi qihang xieqing zouming yuting baishan shuijing douke zhangyue yunhe suxiao panlin gechen xihao fanyi pengbo langlang".split(" ")
export const users: User[] = [
  ...NAMED,
  ...MORE.map((name, i): User => ({
    name, source: i % 4 === 0 ? "本地" : "LDAP", role: i % 5 === 1 ? "operator" : "viewer",
    projects: i % 7 === 3 ? ["default", "speech"] : i % 3 === 0 ? ["speech"] : ["default"],
    disabled: i % 13 === 9, lastLogin: i % 11 === 6 ? undefined : `${1 + ((i * 7) % 29)} 天前`, created: `2026/12/${String(1 + (i % 20)).padStart(2, "0")}`,
  })),
]
export const PROJECTS = ["default", "speech"]

/** 角色能做什么，按 docs/design/07-api.md 的角色说明整理。 */
export const ABILITIES: { title: string; roles: Role[] }[] = [
  { title: "查看自己项目里的对象，做连通性检查", roles: ["admin", "operator", "viewer"] },
  { title: "管理部署、服务、音色、压测", roles: ["admin", "operator"] },
  { title: "管理模型和引擎，使用体验页", roles: ["admin", "operator"] },
  { title: "封锁、排空、维护节点", roles: ["admin", "operator"] },
  { title: "添加、设置、移除节点", roles: ["admin"] },
  { title: "管理用户、项目、资源池", roles: ["admin"] },
  { title: "管理 API 密钥、凭据、全局设置", roles: ["admin"] },
  { title: "查看全部项目和审计日志", roles: ["admin"] },
]

export const secrets = [
  { name: "hf-token", project: "default", type: "访问令牌", target: "—", updated: "3 天前" },
  { name: "harbor", project: "default", type: "镜像仓库", target: "robot-yaihub @ harbor.corp", updated: "30 天前" },
  { name: "corp-ca", project: "default", type: "CA 证书", target: "—", updated: "30 天前" },
  { name: "alert-hook", project: "default", type: "其他", target: "—", updated: "12 天前" },
]

/** 部署的标识色，整个控制台里同一个部署用同一个颜色。 */
const SERIES = ["bg-series-1", "bg-series-2", "bg-series-3", "bg-series-4", "bg-series-5", "bg-series-6", "bg-series-7"]
export const seriesOf = (deployment: string) => SERIES[deployments.findIndex((d) => d.name === deployment)] ?? "bg-muted-foreground"

/** 每张卡上放着谁。fault 是坏卡，failed 是启动失败的副本（没有占住卡）。 */
export type Device = { deployment?: string; note?: string; fault?: boolean }
export type ClusterNode = { name: string; gpu: string; state: string; tone: Tone; devices: Device[] }
const place = (count: number, map: Record<string, Device>) => Array.from({ length: count }, (_, i): Device => map[i] ?? {})
const on = (deployment: string, note?: string): Device => ({ deployment, note })
const Q4 = on("qwen4-35b-a3b"), GLM = on("glm-5.3-flash"), Q27 = "qwen3.8-27b", ASR = "qwen3-asr-1.7b"
export const clusterNodes: ClusterNode[] = [
  { name: "gpu-01", gpu: "H100 80GB", state: "在线", tone: "good", devices: place(8, { 0: Q4, 1: Q4, 2: GLM, 3: GLM, 4: GLM, 5: GLM }) },
  { name: "gpu-02", gpu: "H100 80GB", state: "在线", tone: "good", devices: place(8, { 0: Q4, 1: Q4, 2: on(Q27, "排空中"), 3: on(Q27) }) },
  { name: "gpu-03", gpu: "H100 80GB", state: "在线", tone: "good", devices: place(8, { 0: on(Q27, "启动中"), 1: on(ASR), 3: on(ASR, "温备") }) },
  { name: "gpu-04", gpu: "A100 40GB", state: "在线", tone: "good", devices: place(4, { 0: on(ASR), 1: on("qwen3-tts-1.7b"), 2: on("qwen3-embedding-8b"), 3: { note: "降级" } }) },
  { name: "gpu-05", gpu: "H100 80GB", state: "失联", tone: "critical", devices: place(8, { 0: on(Q27, "失联") }) },
  { name: "gpu-06", gpu: "A100 40GB", state: "维护中", tone: "off", devices: place(4, { 2: { fault: true, note: "故障，Xid 79" } }) },
]
const allDevices = clusterNodes.flatMap((n) => n.devices)
export const CLUSTER = { used: allDevices.filter((d) => d.deployment).length, total: allDevices.length, online: clusterNodes.filter((n) => n.tone === "good").length, nodes: clusterNodes.length }

export const ISSUES: { tone: Tone; title: string; detail: string; page: string; since: string }[] = [
  { tone: "critical", title: "节点 gpu-05 失联", detail: "上面有 qwen3.8-27b 的 1 个副本，已经在 gpu-03 重建。", page: "nodes", since: "4 分钟前" },
  { tone: "critical", title: "glm-5.3-flash 副本 #2 启动失败", detail: "显存不足。可以调低上下文长度，或者换成更多张卡。", page: "deployments", since: "12 分钟前" },
  { tone: "critical", title: "private-model-v2 启动失败", detail: "原因没有归类，请查看日志里最后一段报错。", page: "deployments", since: "31 分钟前" },
  { tone: "warn", title: "qwen4-35b-a3b 接近上限", detail: "排队超过 1 分钟，KV 缓存使用率 93%。建议增加副本。", page: "deployments", since: "2 分钟前" },
  { tone: "idle", title: "deepseek-r1 在等待资源", detail: "没有节点同时空闲 8 张卡。", page: "deployments", since: "1 小时前" },
]

export type AuditRow = { id: number; time: string; actor: string; action: string; object: string; status: number; detail: string; source: string }
const AUDIT: [string, string, string, number, string][] = [
  ["admin", "更新部署", "qwen3.8-27b", 200, "引擎版本 v0.34.0 → v0.35.0"],
  ["zhang", "更新服务", "chat-default", 200, "分流 100/0 → 90/10"],
  ["zhang", "节点进入维护", "gpu-06", 200, ""],
  ["viewer", "删除部署", "glm-5.3-flash", 403, "没有权限"],
  ["admin", "写入凭据", "hf-token", 200, "轮换"],
  ["admin", "登录", "admin", 200, ""],
  ["sunhao", "登录", "sunhao", 401, "密码错误"],
  ["liuyang", "新建压测", "qwen4-35b-a3b", 200, "目标 P95 首 token 500 毫秒"],
]
const LATEST = new Date(2026, 11, 24, 10, 12, 40).getTime()
export const audit: AuditRow[] = Array.from({ length: 328 }, (_, i) => {
  const [actor, action, object, status, detail] = AUDIT[(i * 5 + (i >> 3)) % AUDIT.length] ?? AUDIT[0]!
  const time = new Date(LATEST - i * 4_127_000).toLocaleString("zh-CN", { hour12: false, year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit" })
  return { id: 1328 - i, time, actor, action, object, status, detail, source: `10.0.8.${20 + (i % 5)}` }
})

export type Project = { name: string; description: string; quota: string; used: number; pools: string[]; rpm: string; tpm: string; inflight: string; sessions: string }
export const projects: Project[] = [
  { name: "default", description: "默认项目", quota: "", used: 13, pools: [], rpm: "", tpm: "", inflight: "", sessions: "" },
  { name: "speech", description: "语音业务", quota: "5", used: 4, pools: ["default", "prod"], rpm: "6000", tpm: "", inflight: "", sessions: "200" },
]
export const POOLS = ["default", "prod"]

/** 近 1 小时，每分钟一个点，最后一点就是当前值。 */
const series = (now: number, swing: number, seed: number) => {
  const noise = (i: number) => { const v = Math.sin(i * 12.9898 + seed * 78.233) * 43758.5453; return v - Math.floor(v) - 0.5 }
  const wave = (i: number) => Math.sin(i / (6 + seed) + seed) + (noise(i) + noise(i - 1) + noise(i - 2)) * 0.6
  return Array.from({ length: 60 }, (_, i) => Math.max(0, now + swing * (wave(i) - wave(59))))
}
export const TRENDS = { requests: series(38.8, 4, 9), ttft: series(290, 22, 3), errors: series(0.3, 0.09, 1) }

export const EVENTS: { tone: Tone; object: string; text: string; time: string; actor?: string }[] = [
  { tone: "warn", object: "qwen4-35b-a3b", text: "接近上限", time: "10:12" },
  { tone: "critical", object: "gpu-05", text: "节点失联", time: "10:10" },
  { tone: "critical", object: "glm-5.3-flash", text: "副本 #2 启动失败", time: "10:02" },
  { tone: "good", object: "qwen3.8-27b", text: "开始更新到 v0.35.0", time: "09:58", actor: "admin" },
  { tone: "good", object: "chat-default", text: "分流改为 90 / 10", time: "09:41", actor: "zhang" },
  { tone: "off", object: "gpu-06", text: "进入维护", time: "09:20", actor: "zhang" },
]
