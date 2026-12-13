# 知识索引、混合检索与文档治理

知识模块为 `mechanism_agent` 与 `telltale knowledge` 命令提供本地 Markdown 运行手册、架构文档与规范说明的索引、双路混合检索、版本生命周期过滤及任务感知压缩能力，全部数据持久化在本地 SQLite 中。

## 核心代码路径

- `internal/knowledgeindex/pipeline/`：Markdown 文档加载、标题结构分块、上下文前缀生成与事务入库流水线。
- `internal/knowledgeindex/search/`：知识检索服务（`service.go`）、查询缓存、索引版本感知与重排序器（`reranker.go`）。
- `internal/env/knowledge/vectorstore/`：SQLite 向量存储（`sqlite.go`）、FTS5 关键词与向量双路混合召回（`hybrid.go`）、文档策略过滤（`policy.go`）。
- `internal/env/knowledge/lexical/text.go`：中英文混合词项切分（英文保留下划线标识符，中文按相邻双字生成词项）。
- `internal/env/knowledge/documentpolicy/policy.go`：`.meta.json` 文档状态解析、校验与 `current`/`history` 过滤规则。
- `internal/knowledgeindex/knowledgecompression/compression.go`：基于 `quick_chat_model` 的任务感知原文段落选择器。
- `internal/cli/knowledge.go` 实现 `telltale knowledge index`、`recall` 和 `annotate`。`internal/server/file_upload.go` 处理 `/api/upload` 并触发索引，上传和命令行索引共享 `internal/appconfig/config.go` 对 `file_dir` 的解析规则。

## 索引流水线

```mermaid
flowchart LR
    MD["Markdown 文件与 .meta.json"] --> Load["Loader 加载原文与策略元数据"]
    Load --> Split["Markdown 标题分块与结构路径提取"]
    Split --> Ctx{"contextual_enabled?"}
    Ctx -- "true" --> Gen["quick_chat_model 生成分块上下文前缀"]
    Ctx -- "false" --> Emb["Embedding 逐块生成向量"]
    Gen --> Emb
    Emb --> Tx["SQLite 单事务原子替换来源分块 + 更新 FTS5 + 递增索引版本"]
```

- **上下文增强索引**：`knowledge_index.contextual_enabled` 默认为 `true`。索引时调用 `quick_chat_model` 为每个分块生成不超过 160 个估算 tokens 的简短上下文（请求上限 1024 tokens，超时 60 秒）。当整篇父文档超出模型窗口时，自动切换为完整章节上下文并在元数据 `_context_scope` 中标记为 `section`。
- **原文与索引分离**：计算向量与重排序时使用“生成上下文 + 原始分块”，而返回结果中的 `content` 与证据中的 `runbook_rule` 始终保留分块原文，`_context_prefix` 仅存于元数据。
- **预算与幂等复用**：`embedding_model.max_input_tokens` 默认 `2048`，按 UTF-8 字节数保守控制长度并逐块调用 Embedding（超时 30 秒）。元数据记录来源路径、章节路径、文档与分块 SHA-256、提示词版本与模型身份，全部匹配时直接复用已有上下文。
- **原子提交**：单个来源文件的全部分块生成成功后，在同一 SQLite 事务内替换该来源的旧分块、更新 FTS5 关键词索引并递增索引版本号；失败时保留该来源原有索引，不影响同目录其他文件。空文件会清除自身旧分块。

## 双路混合召回与重排序

1. **关键词路（BM25）**：基于 SQLite FTS5 表对分块原文、生成上下文与来源标题执行 BM25 检索，不执行模型查询扩写。
2. **向量路（Dense Cosine）**：进程内按数据库与索引版本维护一份归一化向量快照，跨进程 CLI 更新后自动刷新；执行精确余弦相似度扫描。
3. **RRF 融合**：两路各自取前 `knowledge_retrieval.hybrid_candidates`（默认 `12`）条候选，按排名使用公式 $\text{score} = \sum \frac{1}{k + \text{rank}}$（`rrf_k` 默认 `60`）融合排序。同分时依次按关键词排名、已核验文档优先、文档 ID 固定排序。
4. **重排序与缓存**：融合结果送入重排序器取前 `rerank.top_n`（默认 `3`）条。查询缓存（`cache_ttl_seconds` 默认 `120`，`cache_max_entries` 默认 `256`）按检索模式、版本、时间点与数据库索引版本隔离，并在文档生效、失效或核验边界自动过期。

## 显式文档状态与生命周期治理

在文档同路径下创建 `<文件名>.meta.json` 显式声明文档状态，文件大小上限 64 KiB，拒绝未知字段：

```json
{
  "state": "current",
  "version": "v2",
  "verified_at": "2026-11-04T00:00:00Z",
  "verified_by": "service-owner",
  "valid_from": "2026-11-04T00:00:00Z",
  "valid_until": "2027-01-01T00:00:00Z"
}
```

| 字段 | 规则说明 |
| :--- | :--- |
| `state` | 枚举值：`unverified`、`current`、`planned`、`deprecated`。无 `.meta.json` 时按 `unverified` 处理 |
| `version`、`verified_at`、`verified_by` | 当 `state` 为 `current` 时三者均为必填项；时间采用 RFC3339 格式 |
| `valid_from`、`valid_until` | 左闭右开有效期区间 `[valid_from, valid_until)`，结束时间必须晚于开始时间 |
| `superseded_by` | 指向替代来源标识；设置该字段时 `state` 不能为 `current` |

- **检索模式**：
  - `current`（默认）：仅返回处于当前有效期内的 `current` 与 `unverified` 文档，过滤 `planned`、`deprecated`、被替代及未生效/已失效文档；过滤发生在两路候选上限截断之前。
  - `history`：允许检索历史与失效文档，支持配合 `--version` 精确版本或 `--as-of` 时间点查询。
- **元数据原地更新**：执行 `telltale knowledge annotate --source <SOURCE> [--metadata FILE]` 可在事务内直接更新已索引分块的 `document_policy` 并使缓存失效，保留原分块与向量，不调用任何模型。

## 任务感知原文段落压缩

通过 `knowledge_compression.strategy` 控制知识工具返回内容的压缩方式：

- `baseline`（默认）：采用固定投影与长度裁剪。
- `task`：当检索结果超出当前工具内容预算时，调用 `quick_chat_model` 依据当前诊断问题与证据缺口选择原文段落编号，保留邻近条件段落与来源元数据，不改写引文内容，移除重复表示并重新签发部分结果标记；原始授权结果另存为 `audit_only` 记录，排除于模型记忆与 Claim 输入之外。
- `generic`：移除问题目标的对照模式，用于评测消融实验。

选择器输入上限为 `12000` 估算 tokens（同时受 `quick_chat_model` 窗口、输出预留与安全余量约束），单次输出上限 `4096` tokens，超时 60 秒，单次请求最多调用 5 次。
