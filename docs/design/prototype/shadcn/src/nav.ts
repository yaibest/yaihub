import { ActivityIcon, BoxesIcon, LayoutGridIcon, ServerIcon, SettingsIcon, type LucideIcon } from "lucide-react"

export type NavLeaf = { page: string; title: string }
export type NavGroup = { title: string; icon: LucideIcon; page?: string; items?: NavLeaf[] }

export const NAV: NavGroup[] = [
  { title: "总览", icon: LayoutGridIcon, page: "overview" },
  {
    title: "模型服务",
    icon: BoxesIcon,
    items: [
      { page: "services", title: "服务" },
      { page: "deployments", title: "部署" },
      { page: "models", title: "模型" },
      { page: "engines", title: "引擎" },
      { page: "bench", title: "压测" },
    ],
  },
  {
    title: "算力资源",
    icon: ServerIcon,
    items: [
      { page: "nodes", title: "节点" },
      { page: "pools", title: "资源池" },
    ],
  },
  {
    title: "调用",
    icon: ActivityIcon,
    items: [
      { page: "playground", title: "体验" },
      { page: "voices", title: "音色" },
      { page: "keys", title: "API 密钥" },
      { page: "usage", title: "用量" },
    ],
  },
  {
    title: "系统管理",
    icon: SettingsIcon,
    items: [
      { page: "projects", title: "项目" },
      { page: "users", title: "用户与角色" },
      { page: "audit", title: "审计日志" },
      { page: "settings", title: "系统设置" },
    ],
  },
]

export const href = (...parts: string[]) => `#/${parts.map(encodeURIComponent).join("/")}`

export function locate(page: string): { group?: NavGroup; title: string } {
  for (const group of NAV) {
    if (group.page === page) return { title: group.title }
    const leaf = group.items?.find((i) => i.page === page)
    if (leaf) return { group, title: leaf.title }
  }
  return { title: "没有这个页面" }
}
