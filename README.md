# v2mem

**个人 Agent 记忆系统** —— 一个本地 CLI（命令名 `mem`），把"跨会话该记住的东西"放进一份
可读、可 diff、可同步的 `memory.md`，让 AI 工具在**需要时**查得到，而不是每轮塞进上下文。

**轻量** —— 零 CGO、零外部服务、零常驻进程；直接依赖只有 `modernc.org/sqlite`（纯 Go）
**可读** —— 唯一真理源是 `~/.v2mem/store/memory.md`，SQLite 只是可随时重建的检索索引
**省 token** —— 钩子只注入相关条目；细节留在库内，按需 `mem search`
**多工具** —— 原生接入 12 个 AI 工具，另有单工具 MCP server
**可同步** —— `store/` 是一个 Git 仓库，跨设备只同步 `memory.md` 与 `rules.md`

```bash
curl -fsSL https://raw.githubusercontent.com/v2camp/v2mem/main/scripts/install.sh | bash
mem setup                      # 探测本机已登录的模型 CLI
mem init --harness workbuddy   # 安装文件管线、Skill、MCP 与 hooks
mem search "同步目录"
```

---

## 它解决什么问题

AI 工具的"长期记忆"通常是一个每轮注入的 Markdown 文件：有容量上限，灌满即被尾部截断，
于是陷入「细节写入 → 逼近上限 → 人工压缩 → 又涨回」。

v2mem 把记忆分成两级：

| 层 | 载体 | 内容 | 是否进上下文 |
|:---|:---|:---|:---|
| **Level 1** | 宿主会话文件 / 钩子注入 | 硬规则、当前任务态、按需检索的提示 | ✅ 每轮，有预算 |
| **Level 2** | `~/.v2mem/store/memory.md` | 决策、偏好、踩坑、任务状态 | ❌ 按需检索 |

写入是**批量的、经模型提炼的**：钩子只落候选（`pending.jsonl`），满 3 条或最老一条等满 2 小时，
下一次钩子才调用模型抽成原子事实；无法提炼的进淘汰区（`eviction.jsonl`），不阻塞、不静默丢。

---

## 安装

完整步骤与冲突审查见 [`docs/install.md`](./docs/install.md)。

```bash
# 发布版（推荐）：下载预编译二进制；失败则浅克隆 main 再构建
curl -fsSL https://raw.githubusercontent.com/v2camp/v2mem/main/scripts/install.sh | bash

# 本地开发：构建后软链到 PATH
make build
ln -sf "$PWD/bin/mem" "$(go env GOPATH)/bin/mem"
```

`mem init --harness <宿主>` 会：

1. 创建 `~/.v2mem/store/`、内置 Skill、规则文件与索引目录；
2. 写入宿主 Skill 与 MCP 配置（WorkBuddy / Cursor 自动写 JSON，其余走面板）；
3. 合并写入 hooks（不覆盖用户配置、幂等、首次备份 `.v2mem.bak`）；
4. 跑四项冒烟：Skill 可读、MCP 单工具可列、Hook 可注入、模型可用。

模型不可用时 `init` 会报错并提示先跑 `mem setup`；`mem setup --mode api` 可改用 API。

---

## 快速开始

```bash
mem search "记忆库 数据"          # 检索已定记忆
mem search --scope current "构建"  # 当前工程 + 全局
mem status                        # 六项计数 + 健康摘要（阻断 / 提示）
mem closeout --summary "完成：把旧库迁到文件真理源"
mem harness --json                # 12 个宿主的接入层级与配置落点
```

> ⚠️ **选项写在位置参数之前**：`mem search --json "查询"`。Go 的 flag 在首个非选项参数处停止解析。

---

## 三种接入方式

**CLI**（人工检索与收尾）· **AI 工具钩子**（自动注入与捕获）· **MCP**（任何支持 MCP 的工具按需调用）。

### 钩子

| 等级 | 含义 | 覆盖 |
|:---|:---|:---|
| `native` | 有原生 shell 钩子，事件触发即执行（代码强制） | Claude Code、TraeCode、TraeWork、CodeBuddy、WorkBuddy、Qoder 系、Codex、Cursor |
| `bridge` | 通过官方桥接包复用他家钩子协议 | DeepSeek Harness |
| `instruction` | 无原生钩子，写指令块靠模型遵守（概率性） | `mem init --scope instruction` 兜底 |

事件分工：

- `SessionStart`：注入反思约定 + 一行健康摘要 + 最近 3 条相关记忆，并机会性触发一次待处理提炼；
- `UserPromptSubmit`：按 query 检索当前工程 + 全局，最多 3 条；本会话内异步深检的阻断结论补投一次；
- `PreCompact`：按 query 检索当前工程 + 全局，最多 3 条；
- `PostToolUse` / `Stop` / `SessionEnd`：只落候选，不写正式记忆；
- 回复里出现 `V2MEM_REFLECT` 时，该条收尾文本以 `closeout` 来源入库候选。

钩子**永不阻断宿主**：参数错误、模型不可用、索引损坏都只写 stderr，进程仍以 0 退出。
总开关：`MEM_NO_AUTOMATION=1`（显式 closeout 仍可写入）。

### MCP

`mem mcp` 只暴露**一个**工具 `mem`，用 `action` 区分：

| action | 作用 |
|:---|:---|
| `search` | 检索（scope/project/limit） |
| `eviction` | 查看淘汰区（按工程/原因过滤） |
| `rules_propose` / `rules_apply` | 生成 / 应用规则补丁 |
| `replay` | 用选中样本回放规则 |
| `memory_apply` | 批量更新 / 删除正式记忆 |
| `closeout` | 声明任务收尾 |
| `status` | 读取状态面板 |

```json
{ "mcpServers": { "v2mem": { "type": "stdio", "command": "mem", "args": ["mcp"] } } }
```

GUI 宿主不继承 shell 的 PATH，建议 `command` 写绝对路径。

---

## 命令一览

| 命令 | 说明 |
|:---|:---|
| `mem init --harness <宿主>` | 安装文件管线 + Skill + MCP + hooks（`--dry-run` 只看不写） |
| `mem setup [--mode cli\|api\|off]` | 配置批量提炼的模型来源；`--status` / `--undo` / `--dry-run` |
| `mem hook` | 宿主钩子入口（读 stdin JSON，stdout 输出注入内容） |
| `mem mcp` | MCP server（stdio，唯一工具 `mem`） |
| `mem search "<查询>"` | 检索；`--limit` / `--project` / `--scope current\|global\|all` / `--json` |
| `mem status [--json\|--line\|--deep]` | 六项计数 + 健康摘要；`--deep` 真实探测 primary/fallback |
| `mem observe [--week YYYY-Www]` | 按周观测：准入 / 加工 / 记忆 / 丢弃 / 读侧 / 同步健康度 + 记忆与丢弃区抽样（各 ≤20 条） |
| `mem sync <远端> [分支]` | 同步 `store/` 的 `memory.md` 与 `rules.md`；冲突由模型合并，失败则暂停保留现场 |
| `mem migrate [--dry-run]` | 旧 SQLite 一次性迁移到 `memory.md`（只读旧库并备份） |
| `mem closeout [--summary ...]` | 记录一次任务收尾候选 |
| `mem uninstall --harness <宿主>` | 只摘带 `# v2mem` 标记的条目（`--all` 全部） |
| `mem harness [--json]` | 只读诊断：宿主接入层级与配置落点 |

被 v2mem **直接管理**的只有 `memory.md` 里的条目；`pending` / `eviction` / 指标 / 索引都是本地中间产物。

---

## 数据与隐私

| 路径 | 内容 | 是否同步 |
|:---|:---|:---|
| `~/.v2mem/store/memory.md` | **唯一真理源**：一条事实一行，每条 ≤30 字符 | ✅ |
| `~/.v2mem/store/rules.md` | 规则：`*` 全局、`@project:<name>` 工程级 | ✅ |
| `~/.v2mem/pending.jsonl` | 待提炼候选（上限 500 条） | ❌ |
| `~/.v2mem/eviction.jsonl` | 淘汰区：被过滤 / 提炼失败的样本 | ❌ |
| `~/.v2mem/index/mem.db` | 派生 SQLite FTS 索引，可随时由 `memory.md` 重建 | ❌ |
| `~/.v2mem/metrics/<day>.jsonl` | 每日沉淀 / 命中 / 淘汰计数 | ❌ |
| `~/.v2mem/model.json` | 模型来源（CLI 名或 API 配置，含密钥，`0600`） | ❌ |

**外发范围**：只有候选正文会发往你配置的模型（CLI 所连远端或 API）。本机不另存模型副本。
`memory.md` 不含密钥：规则引擎在入库前按敏感词与模式丢弃疑似密钥。

`memory.md` 可以放进你自己的私有 Git 仓库 —— `mem sync` 只提交这两个文件，不碰索引与中间数据。
**绝不要把 `~/.v2mem` 放进 iCloud / Dropbox / OneDrive 等同步盘**。

---

## 设计要点

| 要点 | 一句话理由 |
|:---|:---|
| 文件是真理源，SQLite 只是索引 | 索引损坏可重建；对话与同步都不依赖二进制格式 |
| 一条事实 ≤30 字符 | 强制原子化；超长内容由模型拆分，拆不动就淘汰而不是截断 |
| 写入必须经模型批量提炼 | 钩子只落候选，避免过程叙述、工具噪声直接污染正式记忆 |
| 中文一元 + 二元分词 | FTS5 内置分词器对中文不可用：整串汉字被当一个词，trigram 有 3 字符下限 |
| 钩子绝不阻断宿主 | 记忆系统故障不该中断用户会话 |
| 规则与记忆同一份文件 | 用户可读、可 diff、可回滚；内置规则与自定义规则同构 |

完整推理见 [`docs/DESIGN.md`](./docs/DESIGN.md)。

---

## 已知边界

1. **Windows 只做了交叉编译**：并发文件锁与原子替换未在 Windows runner 实测。
2. **无钩子宿主是概率性的**：`instruction` 级接入靠模型遵守，不纳入确定性验收。
3. **模型不可用时停止写入**：候选留在 pending，超过批量阈值后模型仍不可用则进淘汰区。
4. **索引不是实时强一致**：`memory.md` 被手工改动后需要一次提炼或迁移触发的重建；`mem search` 读的是索引。

---

## 文档分工

| 文件 | 读者 | 内容 |
|:---|:---|:---|
| 本文件 | 使用者 | 是什么、怎么装、怎么用、边界 |
| [`docs/VALUE.md`](./docs/VALUE.md) | 所有者 / 未来的 agent | 价值主张、红线、判据（改设计前先读） |
| [`docs/DESIGN.md`](./docs/DESIGN.md) | 深度使用者 | 架构与关键决策索引 |
| [`docs/install.md`](./docs/install.md) | 使用者 | 安装、接入、校验、回滚 |
| [`docs/DEVELOPER.md`](./docs/DEVELOPER.md) | 开发者 | 构建、目录、测试与覆盖率纪律、合并门禁 |

`docs/design-*.md`、`docs/acceptance-*.md` 等是旧架构的设计记录，**已标记为历史**，仅用于追溯；
当前实现以上表四份文档与代码为准。
