# 贡献指南

AI Agent 与程序员遵循同一套规则：开工前先读 [AGENTS](AGENTS.md)，再看[文档索引](docs/README.md)与[有效决定](docs/decisions.md)。

## 完成一次改动

1. 阅读[本地工作记录](docs/dev-rules/worklog.md)，对照需求确认本次目标和可复现的验收场景。
2. 改通用能力前按[开源优先](docs/dev-rules/sources-and-safety.md#open-source)调查，并先查[本机参考索引](docs/dev-rules/workflow.md#local-reference)；网站规则按[站点规则](docs/dev-rules/sources-and-safety.md#site-rules)处理。
3. 按[开发流程](docs/dev-rules/workflow.md#change-loop)从最新 `local` 开工。修改范围清晰的小任务可以在本机主线完成，独立任务使用短分支。
4. 运行 `go run ./tools/check`，按变更补足验证，按 [REVIEW](REVIEW.md) 核对证据。明确暂存路径，执行 `git diff --cached --check` 和 `git commit -s`。交付结果写在本地，跨会话事项记入工作记录。

## 许可、讨论与安全

自有源码和文档采用 [MIT](LICENSE)，不另签贡献协议，每次提交通过 `git commit -s` 附带 DCO（`Signed-off-by`）声明。安全问题按 [SECURITY](SECURITY.md) 私密报告。
