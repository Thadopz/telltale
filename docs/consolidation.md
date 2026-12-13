# 事故诊断沉淀与知识发布

## 运行与配置

`telltale watch` 启动时和之后的巡检周期内检查沉淀条件。持续运行时独立执行沉淀，失败记录在 SQLite 与巡检日志中，巡检规则继续运行。`telltale watch --once` 在规则评估和就绪诊断任务处理后检查一次。巡检由 `watch.enabled` 启用，手动命令可独立运行。

| `consolidation` 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `mode` | `shadow` | `off` 停用运行与审批，保留查询。`shadow` 记录候选与审核。`active` 在批准模式或运行手册草稿时发布知识文档。 |
| `interval` | `6h` | 两次实际运行的最小间隔。SQLite 中的运行时间供各进程共同判定。 |
| `min_new_incidents` | `3` | 运行前所需的未处理、已完成事故诊断次数。 |
| `max_batch_incidents` | `20` | 每轮最多处理的诊断次数。 |
| `default_ttl` | `720h` | 候选默认有效期。 |
| `use_quick_model` | `false` | 启用且 `quick_chat_model` 配置完整时，在确定性候选基础上增加模型提炼。缺少模型配置时使用确定性归并。 |

`telltale consolidate run` 应用时间间隔和数量门槛。`--force` 跳过两项门槛，继续遵循 `off` 和批次上限。存在可处理诊断时才会生成候选。模型服务在有效配置下调用失败时，运行记录为 `failed`，游标保留以供重试。

## 候选与来源

- 模式和运行手册草稿只采用 `covered` 或 `supported` 的断言、与证据匹配的字段及真实证据编号。缺口候选独立聚合重复的 `uncovered` 断言和关联失败查询编号。
- SQLite 的 `consolidation_runs` 保存运行状态，`consolidation_candidates` 保存草稿、来源编号、有效期与审核记录，`consolidation_watermarks` 按诊断任务去重。候选与游标在同一事务提交。
- `telltale consolidate list` 支持 `--state`、`--kind` 和 `--limit`（默认 20，上限 100）。`telltale consolidate show <candidate_id> --json` 返回完整候选，包含事故、证据与断言编号。

## 人工审批与索引更新

本地配置的 `viewer` 可以查询候选，`oncall` 与 `admin` 可以手动运行及审核。HTTP 使用配置的用户和角色，审核备注由请求提供。CLI 的 `--by` 可为已授权操作填写审核人标签，默认使用配置的用户编号。 [CLI 与 HTTP 接口](cli-and-http-api.md)

候选起始状态为 `pending_review`。批准后为 `approved`，拒绝后为 `rejected`。`shadow` 审批只更新 SQLite，后续切换到 `active` 不会重新发布已批准的影子候选。`evidence_gap` 和 `deprecation_proposal` 保留为审核记录。

`active` 模式先记录批准，再在 `file_dir` 下原子发布 `consolidation/<candidate_id>/summary.md` 与 `.meta.json`。当前文档的元数据包含版本、审批人、审批时间及有效期。指定被替代文档时，将旧文档设置为 `deprecated` 并写入 `superseded_by`。索引回调更新旧来源已索引分块的策略，然后仅索引新文档。新文档索引使用现有知识流水线的模型与向量配置。发布或索引遇到错误时，使用相同审核人和备注重试原批准，可以继续发布或重试索引。

## 核心代码路径

- `internal/consolidation/` 包含采集、提炼、校验、游标与审批发布。
- `internal/runtime/consolidation.go` 装配统计或模型提炼器及知识索引回调。
- `internal/cli/watch.go` 调度背景任务，`internal/cli/consolidate.go` 提供手动运行与候选管理。
- `api/chat/v1/consolidation.go` 定义接口契约，`internal/server/consolidation.go` 校验权限和请求，并执行运行及审核。
