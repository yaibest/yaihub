---
status: accepted
---

# 控制台的组件用 shadcn/ui

控制台改用 shadcn/ui：组件源码复制进 `web/console/src/components/ui`，行为由 Base UI 提供，样式用 Tailwind CSS。原来全部自建组件，弹窗、菜单、下拉框、侧栏这些交互要自己处理焦点、键盘和层叠，细节总有遗漏，看起来也不像成熟产品。

## Considered Options

- **继续自建**：没有依赖，但每个交互组件都要重做一遍无障碍和边界情况。
- **Ant Design、Arco、Semi**：组件最全，但自带一套明显的风格，改成“夜航·黑白”要和它的主题对抗。
- **Mantine、HeroUI**：好上手，但样式改到位要覆盖很多默认值，升级时容易坏。

## Consequences

- 复制进来的源码归我们维护，可以直接改；上游更新要手动合并。它们是 MIT 许可证，许可证原文保留在 `web/console/src/components/ui/LICENSE`。
- 颜色仍然只来自 `docs/design/tokens/tokens.css`，在 `web/console/src/styles.css` 里映射成 Tailwind 的颜色名。
- 页面不直接用 `components/ui`，而是用 `src/ui` 里的业务组件（按钮带权限判断、弹窗带尺寸分级、表格带分页）。以后换组件库，改动集中在 `src/ui`。
