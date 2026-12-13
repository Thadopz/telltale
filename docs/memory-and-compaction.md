# 会话持久化、上下文压缩与长期记忆

本模块负责维护本地 SQLite 状态库、多轮对话原始记录、结构化会话压缩以及基于 Profile/Event 模型的异步长期记忆提取与召回。

## 核心代码路径

- `internal/storage/sqlite.go` 初始化 SQLite、配置 WAL 和迁移表结构，`internal/storage/knowledge_search.go` 迁移知识检索表。
- `internal/memory/mem.go`、`store.go`、`session_state.go`、`tool_result.go`：会话消息存储、工具记录持久化与敏感信息脱敏（`redaction.go`）。
- `internal/memory/context_compaction.go`、`task_compaction.go`、`context_layers.go`：结构化会话压缩策略、不可丢失关键事实（`ContextFact`）提取与分层上下文拼接。
- `internal/memory/memory_v2.go`、`memory_buffer.go`、`memory_worker.go`、`memory_extractor.go`、`memory_context.go`、`memory_api.go`、`memory_filter.go`、`memory_metrics.go`：Profile/Event 长期记忆缓冲区、后台提取工作线程、上下文注入与管理接口。
- `internal/server/memory.go` 和 `internal/server/memory_scope.go` 提供记忆管理 HTTP 接口和访问范围，`internal/cli/memory.go` 实现 `telltale memory flush`。

## SQLite 存储与会话状态

默认数据库文件位于 `data/telltale.db`（可通过 `storage.sqlite_path` 或环境变量 `SUPERBIZ_SQLITE_PATH` 覆盖）。启动时由 `storage.Initialize` 自动执行顺序迁移，统一管理会话消息、会话压缩快照、工具结果、长期记忆表、知识文档与 FTS5 索引、巡检规则状态、事故与诊断任务以及 PostgreSQL 慢查询历史采样记录。

所有交互式会话（CLI 显式传入 `--conversation-id` 或 HTTP 携带 `ConversationId`）的原始消息均完整保存在 SQLite 中。压缩操作保留全部原始记录，并通过已压缩消息计数定位后续增量读取位置。

## 结构化会话压缩

当准备下一次诊断请求时，若待送入模型的历史消息数与估算 token 达到压缩阈值，系统触发结构化压缩：

```mermaid
flowchart LR
    Hist["SQLite 原始消息 + 旧压缩状态"] --> Check{"超过 trigger_ratio?"}
    Check -- "否" --> Direct["直接拼接最近消息"]
    Check -- "是" --> Call["quick_chat_model 合并旧状态与待归档消息"]
    Call --> Verify["校验 JSON 完整性、原文引用、消息哈希与字符长度"]
    Verify -- "通过" --> Save["持久化新压缩状态与 ContextFact"]
    Verify -- "失败" --> Keep["保留原状态并返回压缩错误"]
```

- **保留结构**：压缩状态保存当前目标、约束条件、报告事实、假设状态、证据缺口与下一步计划。每项条目附带原文引用与消息哈希供程序校验来源；同时通过正则与结构化规则单独提取 `ContextFact`（包括 `ev_`/`fq_` 证据编号、HTTP 状态码、接口路径、订单号、Trace ID、SQL Digest、Claim 与假设状态标识），避免精确标识符在自然语言压缩中丢失。
- **调用限制**：调用 `quick_chat_model` 执行压缩，超时 60 秒，输出上限 `8192` tokens；最近 `min_recent_messages`（默认 `4`）条消息始终保持原文完整。
- **失败保护**：模型调用失败、超时、输出截断、来源引用无效或持久化失败时，保留原有压缩状态并返回错误。

### 会话压缩配置项

| 配置项 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `context.compaction.max_tokens` | `0` | 设为 `0` 时按 `quick_chat_model`（及故障转移模型）可用预算动态推导 |
| `context.compaction.trigger_ratio` | `0.70` | 触发压缩的预算占比阈值 |
| `context.compaction.target_ratio` | `0.55` | 压缩后期望降至的预算占比 |
| `context.compaction.min_recent_messages` | `4` | 始终保留原文的最近消息条数 |
| `context.compaction.max_summary_chars` | `6000` | 压缩状态最大字符数 |
| `context.compaction.max_facts` | `256` | 独立保留的 `ContextFact` 上限 |

## Profile/Event 长期记忆

长期记忆以 `(TenantID, UserID)` 构成的 `MemoryPrincipal` 为完整隔离边界，防止跨租户用户编号冲突。数据分为两类：

- **Profile（用户画像槽位）**：记录持久化偏好、职责角色与环境约束。新提取的槽位先进入 `profile_candidates`（默认有效期 `30` 天），经人工确认接口生效为 `active` 状态；支持版本化管理与撤销删除。
- **Event（记忆事件）**：记录跨会话的排障事件摘要、标签、实体、发生时间、时间置信度及关联证据编号。支持活跃窗口（默认 `30` 天）、保留周期（默认 `180` 天）与单用户事件上限（默认 `5000` 条）。

### 运行模式（`memory.mode`）

| 模式 | 异步提取 | 上下文注入 | 适用场景 |
| :--- | :--- | :--- | :--- |
| `off` | 关闭 | 关闭 | 完全禁用长期记忆 |
| `shadow`（默认） | 开启 | 关闭 | 后台提取并落库，便于评估提取质量与成本，不影响模型回答 |
| `active` | 开启 | 开启 | 在 `PrepareContext` 阶段按 `max_content_ratio`（默认 `0.20`）与 `profile_ratio`（默认 `0.40`）将 Profile 与 Event 注入回答上下文 |

### 异步提取工作流

1. 对话结束后，增量消息写入会话记忆缓冲区（状态：`pending` -> `running` -> `processed` / `dead_letter`）。
2. 当缓冲区达到 `memory.buffer.trigger_tokens`（默认 `1024`）、空闲超过 `idle_flush_minutes`（默认 `30` 分钟），或通过 `telltale memory flush` / `POST /api/memory/buffers/{ConversationId}/flush` 手动触发时，缓冲区变为就绪状态。
3. 后台 `MemoryWorker`（由 `serve` 与 `watch` 启动）按 `poll_seconds`（默认 `15` 秒）轮询并获取租约（`lease_seconds` 默认 `60` 秒），在 `extraction_timeout_seconds`（默认 `30` 秒）内调用提取器解析 Profile Candidate 与 Event，失败最多重试 `max_attempts`（默认 `5` 次）。
