# Telltale 功能模块文档

本目录存放 Telltale 各个核心功能模块的设计与使用说明，所有接口、配置项和代码路径均对应当前仓库实现。

## 文档索引

| 文档 | 覆盖模块 | 主要内容 |
| :--- | :--- | :--- |
| [agent-architecture.md](agent-architecture.md) | `internal/diagnosis`、`internal/runner/eino`、`internal/runner/codex`、`internal/env`、`internal/envbridge` | 诊断生命周期、执行器选择、多 Agent 编排、沙箱与诊断环境 |
| [evidence-and-claims.md](evidence-and-claims.md) | `internal/env/evidence`、`internal/env/preflight`、`internal/runner/eino/chat_pipeline/answer` | Evidence 信封结构与签名校验、信任边界、Claim 抽取与覆盖度收敛、高风险输入拦截 |
| [knowledge-and-retrieval.md](knowledge-and-retrieval.md) | `internal/knowledgeindex`、`internal/env/knowledge` | 上下文增强索引、SQLite FTS5 + 向量双路混合召回与 RRF 融合、`.meta.json` 文档状态治理、任务感知原文段落压缩 |
| [memory-and-compaction.md](memory-and-compaction.md) | `internal/memory`、`internal/storage` | SQLite 数据库迁移、会话消息持久化、结构化会话压缩、Profile/Event 长期记忆异步提取与管理 |
| [tools-and-integrations.md](tools-and-integrations.md) | `internal/runner/eino/tools`、`internal/env/sqlobserve`、`internal/env/codeintel` | 工具注册表与领域划分、遥测/日志/支付/K8s/MCP 工具、MySQL/PostgreSQL 只读观测与采样、受控代码快照检索 |
| [watcher-and-incidents.md](watcher-and-incidents.md) | `internal/watcher` | 异常巡检采集器、阈值与连续窗口判定、事故状态机与 SQLite 可恢复自动诊断任务 |
| [consolidation.md](consolidation.md) | `internal/consolidation`、`internal/runtime/consolidation.go` | 已核验素材、低频沉淀、候选审核与知识增量发布 |
| [security-and-authz.md](security-and-authz.md) | `internal/authz`、`internal/actions`、`internal/appconfig`、`internal/server`、`internal/env/sandbox` | RBAC 角色与权限域、能力令牌、三段式审批、网络安全、上传限制与产物访问边界 |
| [cli-and-http-api.md](cli-and-http-api.md) | `internal/cli`、`internal/server`、`api/chat/v1`、`internal/observability`、`internal/eval` | 统一 CLI、HTTP 与 SSE 接口、OpenTelemetry 导出与离线评测 |
