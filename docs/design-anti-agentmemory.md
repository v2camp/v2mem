> **历史文档**：本文描述 v2mem 0.1 的 SQLite 主库架构，相关代码已在 0.2 删除。
> 当前实现见 [DESIGN.md](./DESIGN.md)、[VALUE.md](./VALUE.md) 与 [README.md](../README.md)。

# 不照搬 agent-memory 的 54 tools / iii

> 关联：[`VALUE.md`](./VALUE.md) 红线、[`design-write-governance.md`](./design-write-governance.md) 三态。
> 对照对象：[agent-memory.dev](https://www.agent-memory.dev/)。这里只写取舍，不写它的实现。
> **全面架构参考（可借鉴机制清单、mem0 对照、两边踩过的坑）见 [`design-ref-landscape.md`](./design-ref-landscape.md)。**

v2mem 默认**零常驻、无 HTTP、无 iii**。可以借鉴的是事件模型、离线 spool、import-jsonl、PreCompact 重注入、secret scrub。实现留在 Go 单二进制里：同库另表 + CLI。

## 五条不搬的理由

1. **定位**。v2mem 是单文件二进制、零服务、FTS 本地检索。agent-memory 依赖 Node 和常驻 iii（:3111 / :3113）。照搬就放弃这个差别。
2. **工具面**。54 个 MCP 工具（leases、signals、routines、graph、team…）和「记忆本身四操作」相反。本仓库 MCP 是 `search` / `add` / `ls` / `touch` + 只读 `recall_context`，再加隔离区的 `candidates_ls` / `accept` / `reject`（8 个）。裁决工具是会话内 Agent 的**显式**调用，不是自动裁决，见 [`design-write-governance.md`](./design-write-governance.md) §12；`distill` 仍不进 MCP。
3. **写治理**。对方把 consolidate 收进主记忆。VALUE 要求梦和加工进隔离区。Stop 上直接 consolidate 进 `memories` 是违规。这里是观测 → `candidates` → 显式 `mem accept`。
4. **供应链**。iii pin、多端口、viewer、54 工具矩阵，和「直接依赖只有 modernc sqlite」冲突。
5. **可借鉴、不搬栈**。observations、spool、import-jsonl、PreCompact、secret scrub 用 Go 表和子命令做完。`mem serve` 一类 loopback **不进** `mem init`，本波也不实现。评测沙箱、写时 channel、统一 scrub、观测 event_id 同样留在这个二进制里：临时库、没有常驻进程、没有 HTTP、consolidate 不直接写主库。

## 默认运行时

| 模式 | 行为 |
|:---|:---|
| 默认 | hook 同步写 `observations`。蒸馏靠下次 `SessionStart` 的短命 proposal spawn，或用户手动 `mem distill --proposal`；每个工程首次 `SessionEnd` 另有一次性冷启动蒸馏，把首会话蒸馏前移 |
| `MEM_NO_AUTOMATION=1` | 唯一总闸：拦掉 SessionStart spawn / 冷启动 / judge spawn 等全部自动动作（S12 已退役 `MEM_DISTILL_SPAWN` 等散闸）；不拦 spool drain 与手动命令 |
| spool | 写库失败时追加 `~/.v2mem/spool/<session>.jsonl`（0600）。SessionStart 有界 drain |

`ps` 里不应有常驻的 `mem`。没有监听端口。
