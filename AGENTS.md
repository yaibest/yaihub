# yaihub 工作规则

yaihub 是开源的大语言模型、语音识别、语音合成部署平台。**计划**决定做什么、按什么顺序；**设计**决定怎么做。

## 做一个任务

1. **找任务。** 在 [docs/plan/README.md](docs/plan/README.md) 查当前阶段，到对应的阶段文件里找到任务编号。只做当前阶段的任务；任务的依赖都标为“完成”后再开始。
2. **读设计。** 读任务“设计”一列链接的文档。名词用 [CONTEXT.md](CONTEXT.md) 里的叫法，代码、界面文字、文档都一样。
3. **按设计实现。** 发现必须偏离设计时，先提出对设计文档的修改，难以回头的另写 ADR；经项目负责人确认后再写代码。
4. **写测试。** 按 [测试策略](docs/plan/engineering.md#测试策略) 选测试层级；没有显卡的环境用假引擎和假设备插件。
5. **收尾。** 逐条核对任务的完成标准、[完成定义](docs/plan/engineering.md#完成定义) 和 [原则检查表](docs/plan/engineering.md#原则检查表)。全部满足后，把任务状态改为“完成”，并写明每一条是怎么验证的。

阶段末尾的关口：填好阶段文件里的关口表，交项目负责人确认。

## 按需查阅

- **写代码**：仓库结构、技术栈、代码约定见 [engineering.md](docs/plan/engineering.md)。
- **改架构或技术选型**：先读 [docs/adr/](docs/adr/) 里已接受的决定。
- **做控制台界面**：[10 视觉规范](docs/design/10-visual-design.md)、`docs/design/tokens/tokens.css`，交互以 `docs/design/prototype/console.shadcn.html` 为准。组件用 `web/console/src/ui`，不直接用 `components/ui`。
- **做技术验证**：报告写进 `docs/spikes/<编号>.md`，结论同步回设计文档。
- **有新需求或新想法**：写进 [backlog.md](docs/plan/backlog.md)。

## 写文档

用中文，句子短，先说结论。一个意思只写在一个地方，其他地方链接过去。
