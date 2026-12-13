# Telltale

[English](README_EN.md) · [模块文档](docs/README.md) · [开发协作](AGENTS.md)

Telltale 是一个证据驱动的后端异常检测与故障诊断 Agent，使用 Go 1.24、CloudWeGo Eino 与 GoFrame 构建。系统通过结构化工具结果、竞争假设验证、双路混合知识检索和分层上下文记忆，协助定位应用、数据库、基础设施及业务链路异常，提供统一命令行、HTTP 适配器与后台异常巡检三种运行形态。

## 核心架构

```mermaid
flowchart TD
    User["命令行 / HTTP API / 异常巡检"] --> Diag["DiagnosticService 诊断服务"]
    Diag --> Prep["Eino 执行器：上下文准备与会话压缩"]
    Diag --> Codex["Codex 执行器"]
    Codex --> Bridge["MCP 环境桥接"]
    Bridge --> Env["诊断环境：只读观测、沙箱与证据验证"]
    Env --> Output
    Prep --> Budget["ContextBudget 预算分配"]
    Budget --> Coord["telltale_chat 主协调 Agent"]

    Coord --> Obs["observability_agent 运行态观测专家"]
    Coord --> Mech["mechanism_agent 设计与实现专家"]

    Obs --> ObsTools["指标 / 日志 / 链路 / 支付 / K8s / 只读数据库工具"]
    Mech --> MechTools["内部文档检索 / 受控代码快照检索"]

    ObsTools --> Guard["Evidence 签名校验与 Claim 收敛"]
    MechTools --> Guard
    Guard --> Output["结构化诊断结论与证据缺口报告"]

    Storage[("SQLite 本地存储")] --- Prep
    Storage --- MechTools
    Storage --- MemWorker["MemoryWorker Profile/Event 异步提取"]
```

现场观测用于判断故障范围，文档与代码用于解释机制。诊断只读，高风险变更须走[独立审批流程](docs/security-and-authz.md)。[执行器与上下文](docs/agent-architecture.md)介绍 Eino 和 Codex 的职责、预算及权限边界。

## 快速开始

### 环境要求

- Go 1.24.4 及以上版本
- 一个 OpenAI 兼容的对话模型服务（用于配置 `think_chat_model` 与 `quick_chat_model`）
- 启用知识库索引与检索时，需要配置 Embedding 模型服务（及可选的重排序服务）

### 准备配置

配置模板位于 [`manifest/config/config.yaml`](manifest/config/config.yaml)。运行时会优先加载同目录下的 `config.local.yaml`，未找到时回退至 `config.yaml`：

```bash
cp manifest/config/config.yaml manifest/config/config.local.yaml
```

编辑 `manifest/config/config.local.yaml`，填入模型服务地址、密钥与模型名称。默认本地 SQLite 数据库路径为 `data/telltale.db`，可通过配置项 `storage.sqlite_path` 或环境变量 `SUPERBIZ_SQLITE_PATH` 覆盖：

```powershell
$env:SUPERBIZ_SQLITE_PATH = "data/demo.db"
```

### 运行服务与命令行

启动兼容 HTTP 服务（默认监听 `http://127.0.0.1:6872`，提供 `/swagger` 与 `/api.json` 接口文档）：

```bash
go run .
```

或者通过统一命令行入口显式启动：

```bash
go run ./cmd/telltale serve
```

执行一次只读故障诊断：

```bash
go run ./cmd/telltale diagnose "支付回调最近大量失败，请分析影响范围和可能原因"
```

### 容器部署

[`manifest/docker/docker-compose.yml`](manifest/docker/docker-compose.yml) 提供了 Telltale 服务与 SQLite 数据卷的默认编排配置，将宿主机配置文件以只读方式挂载至 `/app/config/config.yaml`，数据卷挂载至 `/app/data`：

```bash
docker compose -f manifest/docker/docker-compose.yml up -d
```

## 按任务查阅

- **接入服务**　[CLI 与 HTTP 接口](docs/cli-and-http-api.md)集中维护命令参数、调用示例、SSE 与评测入口。
- **接入数据源**　参阅[工具与集成](docs/tools-and-integrations.md)和[遥测配置示例](manifest/config/telemetry.example.yaml)。先核实所需权限及数据源，再判断查询范围。
- **核实结论**　[证据与断言](docs/evidence-and-claims.md)说明如何区分现场事实、失败查询和未覆盖范围。
- **管理知识与记忆**　[知识索引](docs/knowledge-and-retrieval.md)介绍来源版本与检索，[会话记忆](docs/memory-and-compaction.md)介绍压缩与用户画像。
- **处理事故**　[巡检与自动诊断](docs/watcher-and-incidents.md)介绍事故生命周期，[知识发布](docs/consolidation.md)说明候选审核和发布流程。

## 修改 Agent 行为

[Eino 诊断规则](AGENT.md)随请求加载。[开发协作约定](AGENTS.md)仅用于仓库开发。修改后运行[相关检查](.github/workflows/agent-contracts.yml)。
