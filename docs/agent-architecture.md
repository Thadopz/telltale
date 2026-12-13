# Agent 编排与诊断流水线

CLI、HTTP 与巡检将诊断请求交给 `DiagnosticService`，由服务准备会话、建立诊断工作区并调用配置的执行器。仓库的 `manifest/config/config.yaml` 选用 Codex，需要可执行的 Codex CLI 和可用的模型凭据。显式设置 `agent.runner: eino` 可使用 Eino，省略该项的旧配置也沿用 Eino。

## Coding Agent 按需扫描

普通诊断会话先调用 `discover_telemetry` 选择已授权的 Prometheus 或 Replay 数据源，再通过 MCP 调用 `scan_anomalies`。固定范围的巡检会话不开放全局扫描。扫描只生成调查候选，不创建告警、不自动修复。

请求示例使用示例配置中的数据源，时间为 UTC。实际查询应在疑似变更前留出至少 120 秒的正常基线。

```json
{
  "source": "metrics_prod",
  "start": "2026-12-12T10:00:00Z",
  "end": "2026-12-12T10:07:00Z"
}
```

可用 `services` 和 `metrics` 限定范围，多案例回放需提供匿名 `case_id`。单次最多覆盖 32 个服务，每服务最多发现 100 个指标名，跨服务轮流选取最多 128 项，每批至多 64 项。Prometheus 按 15 秒步长取求值点，短窗口回放保留原始采样周期，两种输入的采样语义不同。

检测器用前 8 个 15 秒桶估计中位数和 MAD，默认要求连续 5 桶上升分数均超过 14.61。默认窗口至少 195 秒且短于 30000 秒。`tools.telemetry.sources.<source>.detection_floors` 可配置按指标单位校准的零基线尺度下限。出现 `floor_fallback` 时有序列使用未校准的回退值。阈值和持续时间来自 RE2-OB 历史回测，不代表线上误报保证。

返回最多三个服务。`onset` 是首次满足持续条件的起始桶，`triggered_at` 是可以确认持续上升的时刻，排名用整个窗口的峰值。`incomplete`、跳过序列和截断信息需随结论保留。无候选不能证明服务正常。按服务、指标与时间通过 `query_metrics`、`search_logs`、`search_traces` 或 `search_changes` 补证，再提交可验证的断言。回放观测不能证明当前生产状态。

### 从服务查到设备

普通 Coding Agent 会话用 `discover_metrics` 找到名称，再向 `describe_metrics` 传入同一范围的 `query` 和 1 到 8 个精确名称组成的 `metrics`。定义依次取自数据源配置、内置表和命名惯例。推测或未知的定义需要核实。名称可见不保证窗口内有样本。

按 [配置示例](../manifest/config/telemetry.example.yaml) 预先采集映射指标，并为目标指标补齐服务、环境和连接标签。对 `metrics_prod` 的 `inventory` 调用 `resolve_entities`，在同一条正值序列上取得 Pod 与节点。`labels` 把实体名映射到源标签，`target_labels` 把目标标签映射到实体名。用返回的 `next_query` 在 `nodes_prod` 的 `hosts` 再查一跳，得到带有 `host` 和 `device` 的过滤条件。每跳都校验权限。应用实例名不能代替主机名。

把这些过滤条件传给指标发现和 `inspect_service` 或 `compare_windows`。后者在两个窗口使用相同选择器。跨窗口归属需分别核实，Prometheus 求值可能沿用最近的样本。多条映射应分别调查，缺失或截断时保留不确定性。Replay 不提供这种标签关联。带标签或实例的窗口查询仅支持 Prometheus 指标，日志和追踪需要单独取证。指标定义和映射只引导后续查询，计数器应比较实测速率。设备丢包的变化本身不能证明具体请求失败的原因。

### 从候选追查异常传播

普通诊断会话可以在授权范围内查排名以外的服务。以下工具沿用 `source`、`environment`、`service`、`start`、`end` 和回放的 `case_id`。双窗查询另传 `baseline_start` 和 `baseline_end`，尽量选择负载可比、互不重叠的窗口。固定范围巡检不开放这三个工具。

- `inspect_service` 检查单个服务最多 16 项指标，可附基线。先核对单位、样本数和跳过原因。分位数时间序列的均值不能当作整个窗口的分位数。
- `compare_windows` 对比双窗，可通过 `log_source` 和 `trace_source` 加入日志模式和调用样本。保留缺失、截断和部分成功状态。
- `analyze_propagation` 从调用链源对比双窗的入边和出边。回放能配对时，额外返回配对数、调用方耗时 P95 和逐对父子耗时差的 P95（毫秒）。差值可能包含调度和传输，不能单独证明网络故障。

`branch_comparison` 只比较当前服务的出边。查到入边异常后，对调用方再次执行 `analyze_propagation`。两窗各有至少 20 对样本时，若配对耗时差 P95 增量达到 20 毫秒和基线绝对值一半中的较大值，就将该边列入 `shifted`。这是尚未在线校准的回放规则。`unchanged` 仅表示未达到增长阈值。

- `single_shift` 需要有未达到增长阈值的其他出边作为对照。优先核对受影响的被调方与链路，保留调用方针对该分支的异常假设。
- `multi_shift` 表示至少两条出边达到阈值。对共同节点补查资源和其他分支，即使它未进入候选排名。
- `no_shift` 表示可比出边均未达到阈值。`insufficient` 表示证据不足。两者都不能证明服务正常，也不能把缺失的边当作正常分支。

### 验证故障机制

先核对首选服务的资源、请求量和容量，保留初判依据。提出一个竞争假设，选取能区分两者的观测。当网络异常仍有可能时，比较 `gap_p50_ms` 与 `gap_p95_ms` 在两窗的变化，检查是否只有尾部升高。结合错误与调用方其他分支，必要时补查链路两端。时延分布无法直接证明丢包。

通过 `discover_metrics` 在授权范围内发现丢包、重传或连接失败计数，再将实际指标名传给 `compare_windows` 的 `metrics`。单条完整计数器序列有至少两个有效点、时间递增且无重置时，`observed_rate_per_second` 表示首末点之差除以实际间隔秒数。核对单位、标签和负载。缺失、截断或重置时保留证据缺口，不用零代替。速率增加也需要结合服务范围和独立证据判断。

单条普通指标序列的 `p50` 和 `p95` 按有效采样点排序取最近秩。结合均值和工作负载区分持续增长与短时尖峰。有资源上限或饱和度观测时再判断容量瓶颈。只有间接证据时，提交假设及后续检查，明确可能推翻假设的观测。

### 提交历史回放结果

回放先在请求时间窗对授权范围执行默认 `scan_anomalies`。保留首个默认扫描的证据 ID。指定服务或指标、修改持续桶数或阈值的扫描只供探索。没有候选时结束调查，不通过降低阈值生成正式候选。

回放调用 `submit_diagnosis` 时只提交 `replay` 对象，使用 `scan_id` 和以下三种 `outcome`。线上仍使用 `claim_set` 与 `draft`，固定巡检不接受回放提交。

| outcome | 含义和补充字段 |
|---|---|
| `not_detected` | 默认扫描没有候选，仅表示已扫描序列未检出持续上升。 |
| `insufficient` | 证据不足，无法支持服务判断。 |
| `hypothesis` | 提交 `service`、`fault` 和单个 `support_id`。候选服务可引用有样本的服务检查、双窗比较或当前调用边。排名以外的服务必须与候选有当前调用边。 |

服务端校验本会话内证据的完整性、有效期、来源、环境、案例和时间范围，保留覆盖缺口与失败查询。回放接受只表示有范围匹配的证据支持调查该服务，无法验证模型选定的故障类型。结果不会生成线上事实或写入可保留的根因假设。

## 核心代码路径

- `internal/runtime/runtime.go` 初始化安全策略、SQLite、审批存储、执行器、OpenTelemetry 和 `MemoryWorker`，`internal/runtime/environment.go` 组装诊断环境的数据来源。
- `internal/diagnosis/service.go`：定义 `DiagnosticService` 接口（`Diagnose`、`DiagnoseStream`、`DiagnoseIncident`），组装完整诊断执行生命周期。
- `internal/runner/runner.go` 定义诊断执行器契约，`internal/runner/eino/runner.go` 接入 Eino，`internal/runner/codex/runner.go` 接入 Codex。
- `internal/env/session.go` 管理单次诊断的身份、范围与证据收集，`internal/env/sandbox/` 提供工作区及产物访问边界，`internal/env/verifier/` 校验证据与结论。
- `internal/envbridge/bridge.go` 将诊断环境能力注册为 MCP 工具，并接收结构化结果提交。
- `internal/runner/eino/chat_pipeline/execution/`：Eino Compose 执行图、主协调 Agent 与领域子 Agent 装配、流式转发与工具搜索中间件。
- `internal/runner/eino/chat_pipeline/diagnostic/`：竞争假设与诊断循环状态管理。
- `internal/runner/eino/contextbudget/`：模型感知上下文预算、工具空间预留与单次工具输出上限分配。
- `internal/runner/eino/models/`：OpenAI 兼容模型客户端封装、请求预算拦截器与提示词缓存（`provider_cache`）。
- `internal/runner/eino/project_context/` 与 `internal/runner/eino/skills/`：仓库上下文文件（默认 `AGENT.md`）与专项排障技能加载。

## Eino 执行流程

```mermaid
flowchart LR
    Start["DiagnoseRequest"] --> Prep["PrepareContext 上下文加载与会话压缩"]
    Prep --> Input["InputToChat 分层拼接与预算裁剪"]
    Input --> Tpl["ChatTemplate 提示词模板渲染"]
    Tpl --> ADK["ADKChatModelAgent 多 Agent 推理与工具调用"]
    ADK --> Converge["ConvergeAnswer 证据核验与 Claim 收敛"]
    Converge --> Result["DiagnoseResult 结构化结果"]
```

1. **PrepareContext**：读取 SQLite 会话历史、已压缩状态与长期记忆（`memory.mode: active` 时生效）；当历史消息超出压缩阈值时触发结构化会话压缩。
2. **InputToChat**：按优先级组装系统上下文、仓库上下文（`AGENT.md`）、选中技能、长期记忆、会话摘要、最近消息与当前用户输入，并按 `contextbudget` 计算结果执行分层裁剪。
3. **ChatTemplate**：将组装后的消息列表渲染为模型输入格式。
4. **ADKChatModelAgent**：运行 Eino ADK `ChatModelAgent`，在共享工具预算与 Evidence 锚点存储约束下执行多轮推理与工具调用。
5. **ConvergeAnswer**：收集本轮轨迹中的结构化 Evidence 与失败查询记录，执行 Claim 抽取与覆盖度校验，生成 `DiagnoseResult`。

### 项目规则与技能

[AGENT.md](../AGENT.md) 是 Eino 的诊断上下文。默认路径相对于进程工作目录，部署时需提供该文件或配置可读路径。加载器验证整个文件的 UTF-8 编码，移除开头的 BOM，再按字符预算裁剪。文件缺失时上下文为空，权限仍由授权器执行。

稳定规则放在历史消息之前，技能、摘要与查询结果按轮次注入。先按角色、领域和能力过滤技能，再按请求相关性排序。完全空的旧接口上下文只允许无任何限制的技能，缺失角色的部分上下文一律拒绝。无作用域的技能不能自动授予领域 Agent。

[AGENTS.md](../AGENTS.md) 只供开发协作。Codex 诊断子进程将 `project_doc_max_bytes` 设为零，避免从工作目录继承开发指令。诊断请求只提供任务与 MCP 约束，评测裁判的参考答案留在评测端。

## Codex 执行流程

诊断服务建立沙箱后，Codex 执行器启动由 `runner.codex.command` 指定的可执行文件，并通过本地 MCP 桥接访问诊断环境。执行器使用 `runner.codex.timeout` 限制运行时间，可通过 `runner.codex.model` 指定模型。结构化结论通过环境桥接提交，由 `internal/env/verifier` 根据已收集的证据和失败查询核验。`telltale env-mcp` 提供同一类环境工具的标准输入输出入口。

## 多 Agent 拓扑与职责划分

系统通过 `agent.topology` 控制编排模式，默认为 `multi`：

- **主协调 Agent（`telltale_chat`）**：作用域为 `coordinator`，拥有通用工具（如 `get_current_time`）及子 Agent 工具封装。负责拆解问题、维护竞争假设、按需委派子 Agent 调查、整合跨领域证据并收敛最终诊断结论。
- **运行态观测专家（`observability_agent`）**：作用域为 `observability_agent`，负责调查实际运行状态。装配告警、指标、日志、链路、业务支付观测、Kubernetes 以及获授权的只读数据库工具（`db_server_health`、`db_active_queries`、`db_wait_events`、`db_locks`、`db_slow_queries`）。
- **设计与实现专家（`mechanism_agent`）**：作用域为 `knowledge_agent`，负责调查系统设计与代码实现。装配内部文档检索（`query_internal_docs`）与受控代码快照检索（`code_search`、`code_read`），输出带来源与版本边界的可验证预测。
- **单 Agent 模式（`single`）**：直接运行指定领域作用域的单个 Agent，适用于定向评测或单域工具调用场景。

### 故障路由的依据

告警要先确认当前影响范围，集群事件能直接说明调度和发布异常，业务标识符则能缩小到特定对象。API 延迟可能来自多个环节，只有与数据库相关的线索才支持优先调查慢查询。具体查询顺序由[观测领域指令](../internal/runner/eino/chat_pipeline/execution/flow.go)维护，协调者保留原始标识符与时间范围，按证据缺口分派任务。

### 竞争假设循环

启用 `agent.diagnostic_hypotheses: true` 后，执行上下文中注入 `runstate.DiagnosticState` 与假设提议工具。Agent 在调查过程中记录候选假设、支持与反驳证据以及剩余验证缺口，最终在 `DiagnoseResult.Hypotheses` 中输出假设演化结果。

## 上下文预算与工具配额

`internal/runner/eino/contextbudget` 在请求开始前集中计算可用预算，保证同步、流式与子 Agent 共享同一份配额：

- **可用输入空间**：基于模型上下文窗口（`context_window_tokens`），依次扣除输出预留（`max_output_tokens`）、系统提示词与工具声明开销（`PromptOverhead`）以及安全余量（`safety_margin_ratio` 默认 `0.10`，下限 `min_safety_margin_tokens` 默认 `2048`）。
- **工具空间划分**：从可用输入空间中预留四分之一作为本轮工具输出总空间，上限 `8000` 估算 tokens（`DefaultToolTotalTokens`）；剩余空间分配给历史对话与其他上下文层。
- **单次工具上限**：单次工具输出不超过总空间且上限 `2000` 估算 tokens（`DefaultToolOutputTokens`），其中预留 `400` tokens（`ToolSigningReserve`）用于 Evidence 签名与元数据，知识段落选择目标为剩余内容空间的 `75%`。
- **并发结算**：并发工具调用先预约配额，返回后再按实际消耗结算；模型调用前由 `models.WithRequestBudget` 执行最终请求体预算检查。

预算校准只在 `context_budget_calibration` 保存聚合统计。调用轨迹区分估算值、实际输入和缓存命中量。提示缓存键按租户和角色隔离，启用 `provider_cache.fail_open` 后，只有服务明确拒绝缓存参数且尚无输出时才移除该参数重试。参见[预算计算](../internal/runner/eino/contextbudget/profile.go)和[缓存策略](../internal/runner/eino/models/provider_cache.go)。

## 模型路由、容错与工具搜索

| 配置项 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `think_chat_model` | - | 复杂诊断与主协调推理模型 |
| `quick_chat_model` | - | 低延迟辅助模型，用于会话压缩、文档上下文生成与知识段落选择 |
| `failover_chat_model` | - | 备用模型，开启 `agent.failover.enabled: true` 后在主模型失败时自动切换 |
| `agent.invoke_model_retries` | `1` | 同步调用单次模型请求最大重试次数 |
| `agent.tool_search.enabled` | `true` | 开启后，当 Agent 工具数达到 `agent.tool_search.min_tools`（默认 `8`）时启用 Eino 动态工具搜索中间件 |
| `provider_cache.enabled` | `false` | 开启后按 `key_field`（默认 `prompt_cache_key`）向兼容模型服务传递提示词缓存键 |
| `project_context.path` | `AGENT.md` | 仓库级上下文说明文件路径，受 `project_context.max_chars`（默认 `12000`）限制 |
| `skills.dirs` | `["skills"]` | 专项技能目录，单次最多选中 `skills.max_selected`（默认 `2`）项 |
