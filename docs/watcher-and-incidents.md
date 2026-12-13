# 异常巡检、事故管理与自动诊断

`internal/watcher` 提供独立于 HTTP 服务的持续异常巡检能力。巡检进程按周期采集观测信号、评估规则阈值与连续窗口状态，维护本地 SQLite 事故生命周期，并可为匹配规则自动创建可恢复的只读诊断任务。

## 核心代码路径

- `internal/watcher/types.go` 与 `config.go`：巡检配置、规则定义、采集快照、检测器状态、事故记录与诊断任务数据结构。
- `internal/watcher/collector.go`：复用内置工具执行指标与告警采集（`payment_metric`、`payment_status_distribution`、`prometheus_alerts`）。
- `internal/watcher/detector.go`：样本量检查、运算符判定与连续窗口防抖状态机。
- `internal/watcher/store.go` 与 `job_store.go`：检测器状态、事故记录与自动诊断任务队列的 SQLite 持久化。
- `internal/watcher/runner.go`：巡检主循环与单轮执行器（`Run` / `RunOnce`）。
- `internal/watcher/diagnosis_worker.go`：后台只读自动诊断任务消费器（租约抢占、超时控制与指数退避重试）。
- `internal/diagnosis/incident.go` 校验事故诊断请求与范围，`internal/cli/watch.go` 和 `internal/cli/incident.go` 提供 `telltale watch` 与 `telltale incident`。

## 巡检与自动诊断流程

```mermaid
flowchart TD
    Tick["巡检周期触发 watch.interval_seconds"] --> Collect["ToolCollector 采集指标或告警快照"]
    Collect --> Detect["Detector 校验最小样本量与阈值运算符"]
    Detect --> Window{"连续窗口状态机判断"}
    Window -- "连续异常 >= firing_windows" --> Open["打开事故 TransitionOpened 写入 SQLite"]
    Window -- "连续正常 >= recovery_windows" --> Resolve["恢复事故 TransitionResolved 更新 resolved_at"]
    Open --> CheckAuto{"watch.diagnosis.enabled 且 rule.auto_diagnose?"}
    CheckAuto -- "是" --> Enqueue["创建 DiagnosisJob pending 入队"]
    Enqueue --> Worker["DiagnosisWorker 抢占租约调用 DiagnosticService.DiagnoseIncident"]
    Worker --> Save["保存结构化诊断结果并关联至 Incident"]
```

## 规则配置说明

巡检功能由 `watch.enabled`（默认 `false`）总开关控制，单条规则支持以下核心字段：

| 字段 | 说明 |
| :--- | :--- |
| `id`、`domain`、`service` | 规则唯一标识、所属领域（`payment` / `observability`）与目标服务名 |
| `collector` | 采集器类型：`payment_metric`、`payment_status_distribution`、`prometheus_alerts` |
| `metric`、`window_minutes` | 观测指标名与采集时间窗口（分钟） |
| `value_path`、`sample_count_path` | 从采集结果 JSON 中提取指标值与样本数的路径 |
| `operator`、`threshold` | 判定运算符（`lt`、`gt`、`count_gt`）与阈值 |
| `minimum_samples` | 最小有效样本数，样本不足时不触发异常判定 |
| `match_labels`、`alert_states` | 针对 `prometheus_alerts` 采集器的标签过滤与告警状态过滤（如 `firing`） |
| `firing_windows`、`recovery_windows` | 触发事故所需的连续异常窗口数与恢复事故所需的连续正常窗口数 |
| `severity` | 事故严重级别（如 `critical`、`warning`） |
| `auto_diagnose` | 事故打开时是否自动创建只读诊断任务 |
| `database_probe` | 包含 `enabled` 与 `target`；仅在 `observability` 领域且同时启用时，自动为事故诊断附加一次锁定目标与时间窗口的受控慢 SQL 查询 |

## 可恢复自动诊断任务

开启 `watch.diagnosis.enabled: true` 后，`DiagnosisWorker` 与巡检循环并行运行：

- **输入隔离**：自动诊断使用 `diagnosis.IncidentDiagnoseRequest`，仅传递结构化的规则、服务、环境、观测值、时间窗口与证据编号，刻意排除原始告警注解与外部采集器原始文本，防止外部不可信内容注入提示词。
- **租约与重试**：任务状态流转为 `pending` -> `running` -> `succeeded` / `failed`。每次执行受 `run_timeout_seconds`（默认 `300` 秒）约束并记录 `lease_until`；失败后按 `retry_delays_seconds`（默认 `[30, 120, 600]` 秒）退避重试，进程重启后可从 SQLite 自动恢复。
- **只读保障**：自动诊断严格复用只读诊断服务，不执行任何变更或自动修复操作。

## 协同后台任务与 CLI 操作

运行 `telltale watch` 时，进程除执行规则巡检外，还会同步驱动：

1. `MemoryWorker`：处理就绪的长期记忆缓冲区。
2. `sqlobserve.HistorySampler`：当 `database.observation_history.enabled: true` 时定时采样 PostgreSQL `pg_stat_statements` 增量。
3. `DiagnosisWorker`：当 `watch.diagnosis.enabled: true` 时消费待执行的自动诊断任务。

使用 `telltale watch --once` 可顺序执行单轮记忆刷新、数据库采样、规则评估与就绪诊断任务，再检查事故沉淀条件后退出。持续巡检独立执行沉淀，接收完成的诊断任务，按时间间隔和新增诊断数量触发。事故状态与诊断详情通过 `telltale incident list` 和 `telltale incident show <id> [--json]` 查看。 [事故沉淀与审批](consolidation.md)
