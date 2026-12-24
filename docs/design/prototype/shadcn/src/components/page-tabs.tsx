import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { href } from "@/nav"

/** 页内标签。每个标签都是链接，可以收藏、可以后退。 */
export function PageTabs({ page, current, items }: { page: string; current: string; items: [string, string][] }) {
  return (
    <Tabs value={current} className="overflow-x-auto overflow-y-hidden border-b">
      <TabsList variant="line">
        {items.map(([key, title]) => <TabsTrigger key={key} value={key} nativeButton={false} render={<a href={href(page, key)} />}>{title}</TabsTrigger>)}
      </TabsList>
    </Tabs>
  )
}
