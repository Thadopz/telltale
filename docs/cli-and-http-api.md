# CLI、HTTP 接口、可观测性与评测体系

本模块涵盖 Telltale 面向操作人员与外部系统的接入层（统一 CLI 与 HTTP/SSE 适配器）、自身运行指标与链路追踪导出（OpenTelemetry），以及用于回归验证的离线评测工具集。

## 核心代码路径

- `cmd/telltale/main.go` 与 `internal/cli/`：统一 CLI 入口与全部子命令实现。
- `main.go`、`internal/server/server.go` 与 `api/chat/v1/chat.go` 分别提供 HTTP 启动入口、路由绑定与请求响应契约。
- `internal/server/` 实现对话、文档上传、审批和记忆管理，`internal/server/sse/` 负责流事件编码与发送，`internal/server/middleware/` 负责 CORS 和 JSON 响应。
- `internal/observability/otel.go` 与 `pipeline.go`：OpenTelemetry Trace 与 Metric 初始化、Agent/工具执行埋点与 OTLP gRPC 导出。
- `internal/eval/`、`cmd/telltale-eval/`、`cmd/telltale-compression-eval/`、`testdata/eval/`、`scripts/`：自动化评测框架、数据集与基准测试脚本。

## 统一 CLI 命令体系

可执行入口位于 `cmd/telltale`，返回规范化退出码（`0` 成功、`1` 运行时错误、`2` 参数用法错误、`130` 信号取消），支持全局参数 `--config-dir PATH` 指定配置目录。

| 子命令 | 主要参数与用途 |
| :--- | :--- |
| `telltale diagnose <question>` | 运行单次只读诊断；支持 `--json` 输出结构化 `DiagnoseResult`、`--conversation-id` 恢复 SQLite 会话、未传参数时从标准输入读取问题 |
| `telltale serve` | 启动 HTTP 适配器；支持 `--host`、`--port` 覆盖 `server.address` |
| `telltale sql <kind>` | 只读数据库观测，`<kind>` 支持 `server-health`、`active-queries`、`wait-events`、`locks`、`slow-sql`、`raw-read`；支持 `--target`、`--source`、`--sort-by`、`--limit`、`--max-bytes`、`--format json\|table`；`slow-sql` 支持 `--last` / `--window` / `--since` / `--until`；`raw-read` 需配合 `--sql` |
| `telltale code search` | 检索受控代码快照；支持 `--query`、`--mode exact\|symbol\|reference\|config`、`--scope business\|api\|config\|migration`、`--limit`、`--read-first`、`--read-mode match_context\|enclosing_symbol` |
| `telltale watch` | 启动后台巡检、记忆处理、数据库历史采样、自动诊断与低频事故沉淀，支持 `--once` |
| `telltale incident list\|show` | 查看 SQLite 事故列表（`--status firing\|resolved`、`--service`、`--limit`、`--json`）与单个事故详情及关联诊断任务（`show <id> [--json]`） |
| `telltale consolidate run\|list\|show\|approve\|reject` | 运行沉淀、按状态和类型列出候选、查看完整来源、审批通过或拒绝，均支持 `--json`。`run --force` 跳过时间和数量门槛。 |
| `telltale knowledge index\|recall\|annotate` | `index [--docs DIR]` 索引 Markdown；`recall --query TEXT [--limit N] [--mode current\|history] [--version VER] [--as-of RFC3339]` 检索知识；`annotate --source SOURCE [--metadata FILE]` 更新文档状态声明 |
| `telltale memory flush` | 手动刷新指定会话的长期记忆缓冲区（`--conversation ID`） |
| `telltale env-mcp` | 通过 MCP 标准输入输出提供受控的只读诊断环境，支持 `--conversation-id` |

### 常用命令示例

从仓库根目录运行时，可用 `go run ./cmd/telltale` 代替已安装的 `telltale`。以下示例按需独立执行，目标、会话、事故和来源须替换成实际值。

```bash
telltale diagnose --conversation-id conv_001 --json "检查数据库连接池"
telltale sql slow-sql --last 30m --limit 20 --format json
telltale sql slow-sql --since 2026-08-11T01:00:00Z --until 2026-08-11T01:30:00Z --target card_service_primary
telltale code search --query callback_worker --mode exact --scope business --read-first
telltale watch --once
telltale incident list --status firing --service card-service
telltale incident show inc_xxx --json
telltale knowledge index --docs data/docs
telltale knowledge recall --query "授权规则" --mode history --version v1
telltale knowledge annotate --source data/docs/runbook.md
telltale memory flush --conversation conv_001
telltale consolidate list --state pending_review --kind pattern --limit 20 --json
telltale env-mcp --conversation-id conv_001
```

历史窗口只适用于慢查询，实时快照不接受历史参数。详见[数据库观测](tools-and-integrations.md)。审批前先核对[候选来源和发布模式](consolidation.md)。

## HTTP 与 SSE 适配器

HTTP 服务基于 GoFrame 构建，默认监听 `127.0.0.1:6872`，自动暴露 OpenAPI（`/api.json`）与 Swagger UI（`/swagger`）。所有业务路由挂载于 `/api` 分组并启用 CORS 与统一响应中间件：

- **同步对话**：`POST /api/chat` 接收 `Id`、`UserId`、`ConversationId`、`Question`，成功时在统一响应的 `data` 字段中返回 `{"answer":"..."}`。
- **流式对话**：`POST /api/chat_stream`，通过 Server-Sent Events（SSE）实时推送安全裁剪后的诊断轨迹事件（`StreamEvent`）与流式回答片段，不暴露原始提示词或全量工具载荷。
- **文件上传**：`POST /api/upload`（`multipart/form-data`），返回保存后的 `fileName`、`filePath` 与 `fileSize`。
- **高风险操作审批**：`POST /api/actions/prepare`、`POST /api/actions/confirm`、`POST /api/actions/execute`。
- **长期记忆管理**：
  - 用户画像：`GET /api/profiles`、`DELETE /api/profiles/{ProfileId}`
  - 画像候选：`GET /api/profile_candidates`、`POST /api/profile_candidates/{CandidateId}/confirm`、`POST /api/profile_candidates/{CandidateId}/reject`
  - 记忆事件：`GET /api/events`、`DELETE /api/events/{EventId}`
  - 缓冲刷新：`POST /api/memory/buffers/{ConversationId}/flush`

### 事故诊断沉淀接口

| 方法与路径 | 参数与返回内容 | 角色 |
| --- | --- | --- |
| `POST /api/consolidation/run` | JSON 可选 `force`，返回本轮状态与计数。 | `oncall`、`admin` |
| `GET /api/consolidation/candidates` | 查询参数 `state`、`kind`、`limit`，返回候选列表及来源编号。 | `viewer`、`oncall`、`admin` |
| `POST /api/consolidation/candidates/{CandidateId}/approve` | JSON 可选 `note`，返回更新后的候选。 | `oncall`、`admin` |
| `POST /api/consolidation/candidates/{CandidateId}/reject` | JSON 可选 `note`，返回更新后的候选。 | `oncall`、`admin` |

响应沿用 `message` 和 `data`。权限不足返回 `403`，候选不存在返回 `404`，审批状态冲突返回 `409`。 [配置与审批流程](consolidation.md)

## OpenTelemetry 自观测

开启 `observability.enabled: true` 后，运行时通过 OTLP gRPC 将自身 Trace 与 Metric 导出至 `observability.otlp_endpoint`（默认 `localhost:4317`）：

- 配置项包括 `service_name`（默认 `telltale`）、`insecure`（默认 `true`）、`trace_sample_ratio`（默认 `1.0`）与 `metric_interval_seconds`（默认 `15` 秒）。
- 自动记录主协调 Agent、领域子 Agent、流式/同步调用耗时（`agent.duration_ms`）、成功/失败计数以及工具执行轨迹 Span。进程退出时通过 `runtime.Close` 优雅刷出缓冲数据。

## 评测与基准测试体系

按任务读取[拓扑对照](../scripts/agent-topology-eval.md)、[竞争假设](../scripts/diagnostic-hypotheses.md)或 [RCAEval](../scripts/rcaeval.md)。SREGym 修复阶段会请求执行变更，仅适用于明确授权的隔离模拟环境，不能用作通用诊断指令。

压缩评测的开发题从[知识索引](knowledge-and-retrieval.md)和[数据库观测](tools-and-integrations.md)提取材料。项目规则保留题读取 [AGENT.md](../AGENT.md)。切换文档版本时重新生成来源哈希和快照，同一轮对照使用同一快照。不要将裁判标注注入作答请求。

项目内置多维度自动化评测工具，用于验证路由准确性、证据约束、上下文压缩与外部基准表现：

| 入口 | 用途与覆盖范围 |
| :--- | :--- |
| `go build ./...` | 构建全部 Go 包与命令入口 |
| `go test ./...` | 全仓库单元测试与集成测试 |
| `go run ./cmd/telltale-eval` | 运行 `testdata/eval/` 下的冒烟测试（`smoke`）、路由分类（`routing`）、安全与编排契约（`contract`）、上下文压力（`context_stress`）、查询结果压力（`query_result_pressure`）与证据消融（`evidence_ablation`）评测 |
| `go run ./cmd/telltale-compression-eval` | 知识压缩分阶段可重复实验（`prepare` / `calls` / `freeze` / `run` / `e2e` / `summarize`），支持 `--baseline-view current` 与 `--baseline-view historical` 两种对照模式 |
| `scripts/rcaeval.py` | RCAEval 根因分析基准评测与诊断报告生成 |
| `scripts/agent_topology_eval.py` | 多 Agent 与单 Agent 拓扑对照评测 |
| `scripts/chunking_eval.py` | Markdown 分块策略、指标与成本评测 |
| `scripts/sregym_driver.py` | SREGym 故障注入场景自动驱动脚本 |
