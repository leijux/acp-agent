# mnemon（第三方代码来源 / 许可）

本目录的 Go 代码是 [mnemon](https://github.com/mnemon-dev/mnemon) 的引擎移植版，
不是独立依赖，也不对应某个 module。许可正文见同目录的 `LICENSE`（Apache-2.0）。

| 项 | 值 |
|---|---|
| 上游 | https://github.com/mnemon-dev/mnemon |
| 版本 | v0.2.15（commit `d739477`） |
| 许可 | Apache License 2.0，正文见本目录 `LICENSE` |
| 取得时间 | 2026-12-02（快照放在本地 `tmp/mnemon`，不进仓库） |

## 移植了什么

| 本仓库 | 上游 | 说明 |
|---|---|---|
| `internal/memory/store/` | `internal/store/` | SQLite 表结构、节点/边读写、软删除、oplog、自动裁剪、合并压缩 |
| `internal/memory/search/` | `internal/search/` | 关键词打分、意图判定、diff/查重、图召回（RRF 锚点 + beam search + 重排） |
| `internal/memory/graph/` | `internal/graph/` | 四类边的自动建立（temporal / entity / causal / semantic）与 BFS 邻域 |
| `internal/memory/model/` | `internal/model/` | `Insight` / `Edge` 数据结构 |
| `internal/memory/embed/` | `internal/embed/` | Ollama / OpenAI 兼容的嵌入客户端（可选，默认不启用） |
| `internal/memory/internal/topk/` | `internal/topk/` | 语义候选的 top-k 选择 |

包路径全部改成 `github.com/leijux/acp-agent/internal/memory/...`，测试随源一起移植。

## 相对上游的改动

1. **不打印 JSON**：每个动作返回结构体，输出格式交给调用方（工具层要中文短文本）。
   `internal/memory/memory.go` 是新增的进程内门面，上游没有这一层。
2. **嵌入端点只在打开时探测一次**，且必须显式设 `MNEMON_EMBED_ENDPOINT` 或
   `ACP_AGENT_MEMORY_EMBED` 才启用 —— 上游每条命令探测一次（2s 超时），对工具循环太贵。
3. **数据目录**默认落在 `acp-agent` 自己的配置目录（`<ConfigDir>/memory/mnemon.db`），
   不碰 `~/.mnemon`；旧的 `~/.mnemon/mnemon.db` 仍可读（`store.MigrateIfNeeded`）。
4. **去掉 CLI 层**：`cmd/`、TUI、server、插件机制与导出/导入命令没有移植，只保留引擎。
5. **单条内容长度按 rune 计**（上游按字节），否则中文只能写到上限的 1/3。

改动处都在源码注释里写明「相对上游」的意图；行为差异以本文件与 `internal/memory/memory.go`
的包注释为准。
