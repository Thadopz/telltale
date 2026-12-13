# 工具体系、数据库观测与外部集成

Eino 执行器通过 `internal/runner/eino/tools` 注册内置工具和配置的外部 MCP 工具，管理权限包装、超时和 Evidence 封装。诊断环境通过 `internal/envbridge` 提供独立的 MCP 接口，供 Codex 执行器或 `telltale env-mcp` 使用。

## 核心代码路径

- `internal/runner/eino/tools/registry.go`、`policy.go`、`authz_wrapper.go`、`invoke.go`、`output.go`、`timeout.go`：工具领域注册、元数据策略、权限包装器、统一调用与输出预算。
- `internal/runner/eino/tools/telemetry.go`、`telemetry_metrics_discovery.go`、`query_metrics_alerts.go`、`log_source.go`、`log_window.go`：遥测发现、指标/日志/链路检索、Prometheus 告警与诊断日志窗口分析。
- `internal/runner/eino/tools/payment_observability.go`：支付异常、指标、订单详情、一致性校验、状态分布与日志检索工具。
- `internal/runner/eino/tools/kubectl.go`：Kubernetes / SREGym 受控 `kubectl` 工具。
- `internal/runner/eino/tools/configured_mcp.go`、`mcp_client.go`：外部 MCP Server 注册与工具域映射。
- `internal/env/sqlobserve/`：MySQL / PostgreSQL 只读数据库观测适配器、查询计划、只读策略与历史增量采样器。
- `internal/env/codeintel/`：受控只读代码快照索引、符号/引用/配置搜索与句柄化边界读取。
- `internal/env/session.go` 管理诊断环境的查询作用域与证据，`internal/envbridge/bridge.go` 将环境能力注册为 MCP 工具。

## 工具领域与内置工具清单

注册表按四个稳定功能领域组织工具，再按 Agent 作用域映射至主协调 Agent、`observability_agent` 与 `mechanism_agent`：

| 领域 | 内置工具 | 所属权限域 | 说明 |
| :--- | :--- | :--- | :--- |
| `general` | `get_current_time` | `tool:time.read` | 获取当前系统时间 |
| `observability` | `discover_telemetry`、`discover_metrics`、`query_metrics`、`search_logs`、`search_traces`、`read_evidence` | `tool:metrics.read` / `tool:logs.read` | 统一遥测数据源发现、指标名/标签探索、指标/日志/Tempo 链路查询与分页原始证据读取 |
| `observability` | `analyze_log_window`、`read_log_evidence` | `tool:logs.read` / 数据源配置权限 | 诊断 HTTP 日志源的窗口聚合、基线对比与样本读取 |
| `observability` | `query_prometheus_alerts` | `tool:metrics.read` | 查询 Prometheus 活跃告警 |
| `observability` | `query_payment_anomaly`、`query_payment_metrics`、`query_payment_order_detail`、`check_payment_consistency`、`search_payment_logs`、`query_payment_status_distribution` | `tool:payment.read` | 支付与订单链路异常、指标、单笔详情、一致性、日志与状态分布观测 |
| `observability` | `kubectl`（按需启用） | `tool:sregym` | 开启 `tools.sregym.enabled` 或具备 `sregym` 角色时注册 |
| `database` | `db_server_health`、`db_active_queries`、`db_wait_events`、`db_locks`、`db_slow_queries` | `tool:database.read` | 由 `observability_agent` 调用的受控只读数据库观测工具 |
| `database` | `mysql_crud` | `tool:database.read` / `tool:database.write` | 仅限人工通过独立审批流程调用的 MySQL 操作工具 |
| `knowledge` | `query_internal_docs` | `tool:docs.read` | 内部运行手册与规范文档的混合检索工具（单次运行最多 5 次检索） |
| `knowledge` / `observability` | `code_search`、`code_read`（按需启用） | `tool:code.read` | 受控代码快照检索与有界读取工具，开启 `code.enabled` 后注册 |

### 工具预算与超时控制

- 工具单次调用超时由 `tools.call_timeout_seconds`（默认 `30` 秒）控制；外部 MCP Server 注册超时由 `tools.mcp_registration_timeout_seconds`（默认 `30` 秒）控制。
- 工具返回大小受 `tools.result_budget` 约束：Agent 路径默认单次上限 `65536` 字节、`50` 行（硬上限 `100` 行），CLI 路径默认上限 `1048576` 字节，SQL 文本截断上限 `1000` 字符，单次最多 `32` 条 `Observation`。

## 只读数据库观测（`internal/env/sqlobserve`）

数据库观测模块通过逻辑目标名称（`database.targets`）隔离连接凭据，Agent 与 CLI 均不接受任意 DSN、主机名或凭据参数，由已配置适配器选择具体引擎实现（支持 MySQL 与 PostgreSQL）：

- **固定只读查询类型**：
  - `db_server_health`（`server-health`）：数据库实例运行状态与连接/吞吐计数器快照。
  - `db_active_queries`（`active-queries`）：当前正在执行的活跃语句快照。
  - `db_wait_events`（`wait-events`）：当前聚合等待事件快照。
  - `db_locks`（`locks`）：当前锁等待与阻塞关系快照。
  - `db_slow_queries`（`slow-sql`）：带时间窗口语义的慢 SQL 排行，支持 `latency`、`frequency`、`resource`、`recent` 等排序模式。
  - `raw-read`（仅限本地 CLI）：允许人工执行受只读策略校验的 `SELECT`、`SHOW`、`EXPLAIN` 语句。
- **历史时间窗口语义**：
  - 仅 `db_slow_queries` / `slow-sql` 接受时间窗口参数（左闭右开 `[start_time, end_time)`），未指定时以目标数据库 `CURRENT_TIMESTAMP` 为终点查询最近 30 分钟，最大跨度 24 小时。
  - MySQL 历史慢查询严格读取 `mysql.slow_log`；PostgreSQL 由 `telltale watch` 按 `database.observation_history.sample_interval_seconds`（默认 `60` 秒）定时采样 `pg_stat_statements` 增量并存储在本地 SQLite（保留 `retention_hours` 默认 `48` 小时）。当目标数据库未启用对应历史数据源时，显式返回证据缺口或 `capability_not_supported`。

## 受控代码快照检索（`internal/env/codeintel`）

当 `code.enabled: true` 且配置了代码仓库快照（如 `code.repositories.card_service`）时，系统提供两阶段只读代码检索：

1. **安全过滤**：按 `include` 白名单（如 `cmd/**`、`internal/**`、`api/**`、`migrations/**`、`manifest/config/**`）与 `exclude` 黑名单（排除 `.git/**`、`vendor/**`、`.env*`、`*.key`、`*.pem`、`*secret*`、`*credential*` 等）构建不可变脱敏快照，单文件上限 `max_file_bytes`（默认 1 MiB）。
2. **`code_search`**：支持四种检索模式（`exact`、`symbol`、`reference`、`config`）与四种路径作用域（`business`、`api`、`config`、`migration`），返回带行号范围、文件摘要、版本一致状态（`version_alignment`）与临时只读句柄（`Handle`）的命中列表（默认最多 `8` 条）。
3. **`code_read`**：凭 `code_search` 返回的同进程临时句柄读取源码片段（支持 `match_context` 或 `enclosing_symbol` 模式），受 `max_read_lines`（默认 `160`）、`max_read_chars`（默认 `24000`）、句柄有效期（`handle_ttl_seconds` 默认 `600` 秒）与单句柄最大读取次数（`handle_uses` 默认 `3` 次）约束。所有代码读取结果均标记为 `static_code`、`RuntimeVerified: false` 与 `untrusted_repository_content`。

## 外部 MCP 集成

在 `tools.mcp_servers` 中配置外部 MCP Server，可将第三方观测、数据库或文档工具按 `observability`、`database`、`knowledge` 域动态挂载到注册表，自动继承统一超时、RBAC 权限校验与 Evidence 封装机制。
