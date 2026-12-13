# 权限控制、高风险审批与安全边界

Telltale 将安全边界贯穿配置启动校验、RBAC 工具鉴权、Agent 能力令牌、高风险操作三段式审批与 HTTP 网络监听控制，确保默认单机运行环境始终处于最小权限与只读保护之下。

## 核心代码路径

- `internal/appconfig/config.go`：配置文件选择（`config.local.yaml` 优先）与运行时安全策略校验（`ValidateRuntimeSecurity`）。
- `internal/authz/authz.go` 与 `preflight.go`：RBAC 权限域、主体身份（`Principal`）、Agent 作用域（`AgentScope`）、短期能力令牌（`AgentCapability`）与工具调用鉴权器（`Authorizer`）。
- `internal/actions/actions.go` 与 `store.go`：高风险变更操作的 `Prepare`、`Confirm`、`Execute` 状态机与 `memory`/`sqlite` 持久化存储。
- `internal/server/server.go` 校验监听地址，`internal/server/middleware/middleware.go` 执行跨域访问规则。
- `internal/server/file_upload.go` 校验上传体积、路径和文本内容，`internal/server/memory_scope.go` 处理记忆接口的作用域。
- `internal/env/sandbox/workspace.go` 限定诊断工作区内的产物访问，`internal/env/sandbox_config.go` 读取工作区根目录、保留策略和产物大小限制。

## RBAC 权限模型与内置角色

系统在 `standalone` 模式下强制要求 `permissions.enabled: true`（仅 `runtime.environment` 为 `test` 或 `eval` 时允许关闭）。当前主体身份来自 `identity` 配置（`user_id`、`tenant_id`、`roles`），未匹配时回落到 `permissions.default_role`（默认 `viewer`）。

### 权限域与内置角色映射

| 角色 | 授予权限域 |
| :--- | :--- |
| `viewer` | `tool:docs.read`、`tool:time.read` |
| `oncall` | `tool:docs.read`、`tool:time.read`、`tool:metrics.read`、`tool:logs.read`、`tool:database.read`、`tool:payment.read` |
| `admin` | `tool:docs.read`、`tool:time.read`、`tool:metrics.read`、`tool:logs.read`、`tool:database.read`、`tool:database.write`、`tool:payment.read`、`tool:sregym` |
| `code_reader` | `tool:code.read` |
| `sregym` | `tool:docs.read`、`tool:time.read`、`tool:metrics.read`、`tool:logs.read`、`tool:sregym` |

### Agent 作用域与能力令牌

除主体 RBAC 角色外，工具注册与调用还同时校验：

1. **Agent 作用域（`AgentScope`）**：工具声明允许的 `AllowedAgentScopes`（`coordinator`、`observability_agent`、`database_agent`、`knowledge_agent`），禁止跨作用域越权调用。
2. **短期能力令牌（`AgentCapability`）**：敏感只读能力（如 `code.read`）需在上下文中持有未过期的作用域能力令牌（默认 10 分钟有效）方可通过校验。
3. **只读风险级别（`RiskLevel`）**：所有诊断路径仅允许 `read_only` 工具；任何 `write_or_risky` 工具均被诊断 Agent 隐藏并拒绝自动调用。

## 高风险操作三段式审批

对于数据库写入或其他高风险工具调用，必须经由独立的 HTTP 审批接口完成人工确认，单次令牌有效期 `10` 分钟，参数大小上限 `64 KiB`：

```mermaid
sequenceDiagram
    participant User as 操作人 / 网关
    participant API as HTTP Actions API
    participant Store as ActionStore (memory / sqlite)
    participant Tool as 受控写入工具

    User->>API: POST /api/actions/prepare (tool_name, arguments_json)
    API->>API: 校验权限、风险级别与 operation_id，计算 arguments_hash
    API->>Store: 保存 pendingAction（10 分钟过期）
    API-->>User: 返回 token、arguments_hash、expires_at

    User->>API: POST /api/actions/confirm (token, arguments_hash)
    API->>Store: 核对主体身份、角色与参数哈希，标记 Confirmed=true
    API-->>User: 返回 confirmed 状态

    User->>API: POST /api/actions/execute (token, tool_name, arguments_json)
    API->>Store: 原子消费已确认令牌，记录 OperationRecord (running)
    API->>Tool: 携带 ToolConfirmation 上下文执行工具
    Tool-->>API: 返回执行输出
    API->>Store: 更新 OperationRecord (complete / failed)
    API-->>User: 返回执行结果
```

- **绑定与防篡改**：`pendingAction` 绑定提交者的 `UserID`、`TenantID`、`RolesKey` 以及规范化参数的 SHA-256 哈希（`ArgumentsHash`）。确认与执行阶段任意字段不匹配或令牌过期均直接拒绝。
- **操作幂等与持久化**：所有写操作强制要求合法的 `operation_id`，执行状态（`pending`、`running`、`unknown`、`complete`、`failed`）写入 `OperationRecord`。通过配置 `actions.store: "sqlite"` 可在进程重启后保持审批与操作记录不丢失（默认 `memory`）。

## 网络与输入安全边界

事故沉淀使用本地 `identity` 配置的角色。`viewer` 可以查询候选，`oncall` 与 `admin` 可以触发运行及批准或拒绝候选。HTTP 审核人取自配置身份，候选编号取自路由路径。 [事故沉淀与审批](consolidation.md)

- **回环监听保护**：`server.Run` 默认拒绝绑定非回环地址；仅当显式设置 `server.allow_remote: true` 时允许监听外部网卡，并要求部署在带身份认证的前置网关之后。
- **跨域白名单**：回环来源的浏览器请求自动放行；其他前端域名须在 `server.allowed_origins` 中精确配置。
- **文件上传约束**：`POST /api/upload` 限制单文件大小不超过 `uploads.max_file_bytes`（默认 `4194304` 字节即 4 MiB），并对文件名与落盘路径执行严格安全校验。
- **日志与记忆脱敏**：`internal/env/evidence/redaction/redaction.go` 提供写入存储及生成摘要前使用的密钥、令牌脱敏逻辑。
