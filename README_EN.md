# Telltale

[中文](README.md) · [Module guides](docs/README.md) · [Contributor instructions](AGENTS.md)

Telltale investigates backend incidents from the CLI, HTTP API or a scheduled watcher. It checks live observations against the scope of each claim. Documentation and source snapshots explain expected behavior. Changes require [independent approval](docs/security-and-authz.md).

## Quick start

Use Go 1.24.4 or later. Copy [the configuration template](manifest/config/config.yaml) to `manifest/config/config.local.yaml` and set the chat provider, model names and credentials. Configure embeddings for knowledge indexing or durable memory.

```bash
go run ./cmd/telltale diagnose --json "Why is the API slow?"
go run ./cmd/telltale serve
```

The CLI calls the runtime directly. Pass `--conversation-id` to resume a conversation. The HTTP server listens on `127.0.0.1:6872` by default. See the [CLI and HTTP guide](docs/cli-and-http-api.md) for commands, endpoints and evaluation tools.

## Storage, identity, and integrations

- SQLite is created automatically at `data/telltale.db` by `internal/storage`.
- Conversations, summaries, session state, tool results, durable memories, watcher state, and incidents are stored in SQLite.
- Knowledge and durable-memory vectors are stored as JSON arrays in SQLite and searched with in-process cosine similarity. The configured embedding provider is still used to create vectors.
- ActionStore uses memory by default. Set `actions.store: sqlite` to persist pending confirmations across restarts.
- Identity comes from `identity.user_id`, `identity.tenant_id`, and `identity.roles`. Gateway request headers are no longer read. The legacy `userId` request field is accepted for compatibility but does not determine identity.
- MCP is optional. With the default empty `tools.mcp_servers`, no log MCP or SREGym MCP is contacted. Only explicitly configured generic MCP servers are registered.

## Diagnosis and context

Eino loads [runtime guidance](AGENT.md) and selects skills within the caller's authority. The Codex runner uses a read-only MCP environment. Keep [development instructions](AGENTS.md) separate. See [agent architecture](docs/agent-architecture.md) and [evidence verification](docs/evidence-and-claims.md).

The [watcher](docs/watcher-and-incidents.md) can schedule a recoverable diagnostic job for a new incident. [Database history](docs/tools-and-integrations.md) relies on MySQL slow logs or PostgreSQL sampling. Live snapshots describe only the instant of collection.

See [knowledge retrieval](docs/knowledge-and-retrieval.md), [conversation memory](docs/memory-and-compaction.md) and [incident review](docs/consolidation.md) for how records are indexed, summarized and approved.

## Verification

```bash
go build ./...
go test ./...
```

`manifest/docker/docker-compose.yml` provides the default Telltale container and SQLite data volume deployment; it does not automatically start MySQL, Milvus, etcd, MinIO, or Attu.
