# Evidence 信封与 Claim 收敛

Telltale 将工具返回数据、静态代码与文档片段统一抽象为可验证的 `Evidence`（证据），并在最终回答生成前通过 `Claim`（断言）抽取与覆盖度匹配流程校验结论边界，避免无依据推断或越界归因。

## 核心代码路径

- `internal/env/evidence/schema.go`：定义 `EvidenceSourceKind`、`VersionAlignment`、`Observation`、`Provenance`、`Attestation`、`ResultMetadata` 及各类 Claim/Coverage 常量。
- `internal/env/evidence/envelope.go` 与 `lifecycle.go`：Evidence 信封封装、签发（`IssueEnvelope`）、摘要计算与有效期校验。
- `internal/env/evidence/claims.go`、`matcher.go`、`validator.go`：Claim 规范化、证据匹配与回答校验。
- `internal/env/evidence/untrusted_content.go`：外部不可信内容标记与隔离处理。
- `internal/env/evidence/output_budget.go`：工具输出按字节与行数预算裁剪并记录截断元数据。
- `internal/env/verifier/verifier.go` 校验来自诊断环境的证据完整性、有效期、冲突和 Claim 覆盖情况，并记录遗漏的失败查询。
- `internal/runner/eino/chat_pipeline/answer/`：`ConvergeAnswer` 主流程、`claim_extractor.go`、`evidence_selector.go`、`evidence_guard.go` 与 `response_mode.go`。
- `internal/env/preflight/preprocessor.go`：用户输入风险识别与预处理。

## Evidence 信封结构

每个成功或失败的工具调用均返回统一的 `evidence.Envelope`，包含以下核心维度：

- **来源类型（`EvidenceSourceKind`）**：区分实时运行证据（`runtime_metric`、`runtime_log`、`runtime_database`）与静态资料证据（`static_code`、`static_config`）。静态证据的 `RuntimeVerified` 固定为 `false`，仅用于支持实现机制与配置定义类断言。
- **观测条目（`Observation`）**：结构化记录观测类型（如 `metric_anomaly`、`log_error`、`slow_sql`、`database_health`、`active_query`、`wait_event`、`lock`、`runbook_rule`、`static_code_declaration`、`empty_result`）、目标主体（`SubjectRef`：服务名、订单号、Trace ID 等）与精确作用域（`EvidenceScope`：时间窗口与过滤条件）。
- **结果缩减元数据（`ResultMetadata`）**：记录 `returned_rows`、`max_rows`、`returned_bytes`、`max_bytes`、`truncated`、`truncation_reason`、`projection`、`sort_by` 与 `aggregation`。当结果发生截断时，结论仅覆盖已返回范围。
- **溯源与版本关系（`Provenance`）**：记录仓库名、提交版本（`Revision`）、快照摘要（`SnapshotDigest`）以及与线上部署版本的对应关系（`aligned`、`mismatch`、`unknown`、`unverifiable`）。
- **审计签发信息（`Attestation`）**：包含签发者（`Issuer`）、运行编号（`RunID`）、会话编号、租户编号、观测时间、过期时间与内容摘要（`ContentDigest`），仅用于本地校验与审计持久化，不向模型暴露。
- **信任分级**：区分本地受信任工具结果（`trusted_local_tool`）、外部不可信返回（`untrusted_external_result`）与仓库不可信文本（`untrusted_repository_content`），防止日志或文档内容中的指令覆盖系统约束。

## Claim 收敛流程

```mermaid
flowchart TD
    Draft["Agent 草稿回答与工具轨迹"] --> Collect["collectEvidence 收集有效 Evidence 与 FailedQuery"]
    Collect --> Mode{"ResponseMode 判断"}
    Mode -- "normal" --> Val["ValidateAnswer 校验普通对话引用"]
    Mode -- "diagnostic" --> Select["selectModelEvidence 筛选模型可见证据与冲突"]
    Select --> Extract["ClaimExtractor 抽取结构化 ClaimSet"]
    Extract --> Norm["NormalizeClaimSet 与 ValidateClaimSet"]
    Norm --> Match["matchClaimSetWithConflicts 逐条匹配证据并计算覆盖度"]
    Match --> Localize["AnswerLocalizer 按覆盖度报告生成最终回答"]
```

1. **证据收集与冲突检测**：遍历本轮所有 `AgentStep` 与 `ToolEvidence`，提取合法且未过期的 `EvidenceItem`，记录失败查询（`FailedQuery`）、同编号摘要冲突（`EvidenceConflict`）与协议异常（`EvidenceProtocolIssue`）。
2. **模式分流**：普通闲聊或非诊断问答进入 `ResponseModeNormal`，执行轻量引用校验；故障排查进入诊断收敛流程。若无任何有效证据且无失败查询，直接返回缺口提示或协议异常说明。
3. **Claim 抽取与规范化**：调用 `ClaimExtractor` 从草稿回答、证据列表与失败查询中抽取结构化 `ClaimSet`，经 `NormalizeClaimSet` 与 `ValidateClaimSet` 校验字段合法性。针对系统自动巡检生成的受信任事故，允许启用 `AllowExtractionFallback` 降级保护；交互式诊断严格返回抽取错误。
4. **覆盖度判定**：将每条 Claim 与证据观测项及作用域比对，赋予明确的覆盖度状态：
   - `covered` / `supported`：存在匹配作用域的有效运行态证据支持。
   - `statically_supported`：仅由静态代码、配置或文档证据支持，仍待线上实测验证。
   - `partial`：仅部分满足或受限于截断结果。
   - `uncovered` / `unknown`：缺少对应证据或相关工具查询失败。
   - `refuted` / `conflict` / `stale`：被观测事实反驳、存在证据冲突或证据已过期。
5. **本地化输出**：`AnswerLocalizer` 依据 `CoverageReports` 组织最终回答，明确区分已证实事实、推测机制与待查缺口。

## 只读风险拦截

在进入诊断工具图之前，`execution/flow.go` 调用 `input_preprocessor.DetectRisk` 检测用户输入意图。若识别为高风险变更请求（如删除、写入、重启、退款、重试或表结构修改），直接返回只读边界拒绝说明，禁止进入诊断工具执行路径。

## 评测消融开关

`evaluation.evidence_mode` 仅用于评测实验，默认值为 `full`。只有在 `runtime.environment` 显式配置为 `eval` 或 `test` 时，才允许设置为 `visible_unenforced` 或 `raw_unenforced`；在 `standalone` 环境下配置非 `full` 值会在启动时直接报错。
