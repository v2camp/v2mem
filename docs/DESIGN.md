# v2mem · 个人 Agent 记忆系统设计

> 项目名 `v2mem`，CLI 命令 `mem`。
> 目标：轻量、单文件、零服务、跨工程 / 跨工具 / 跨设备的个人记忆层。

## 0. 路径约定

| 用途 | 路径 | 理由 |
|:---|:---|:---|
| 代码 | `~/code/v2mem/` | 可 git 管理、可删可重建 |
| **数据** | `~/.v2mem/` | 个人长期资产，不能随代码目录被 `git clean` 带走 |
| 真理源 | `~/.v2mem/store/memory.md` | 文本，可读可 diff 可同步 |
| 规则 | `~/.v2mem/store/rules.md` | 与记忆同构，随 store 同步 |
| 检索索引 | `~/.v2mem/index/mem.db` | 派生 SQLite，可随时重建 |
| 中间数据 | `pending.jsonl` / `eviction.jsonl` / `metrics/` | 本机产物，不同步 |

**纪律：`~/.v2mem` 永不放进任何同步盘（iCloud / Dropbox / Syncthing）。**

## 1. 核心洞察

记忆体系取决于两件事：**怎么存** 与 **怎么用**。

- **怎么用**由宿主策略决定（Claude Code / WorkBuddy / Cursor 各自注入什么、何时注入），**我们无法控制**。
- 唯一可控的杠杆：**在「会话级」被注入的内容里放钩子**，告诉模型「还有一层记忆可以查询」。

因此采用**两级机制**：

- **Level 1 — 会话级注入**：极小，每轮必注入，只承载「触发提示 + 当前任务态」；
- **Level 2 — 文件记忆库**：真正的事实仓库，按需检索，**不进上下文**。

## 2. 存储：文件真理源 + 派生索引

```
~/.v2mem/
├── store/                 Git 仓库（可选）
│   ├── memory.md          唯一真理源
│   ├── rules.md           规则
│   └── .git/
├── pending.jsonl          待提炼候选（上限 500）
├── eviction.jsonl         淘汰区
├── metrics/<day>.jsonl    每日计数
├── index/mem.db           派生 FTS 索引
├── model.json             模型来源（0600）
└── skill/mem/             内置 Skill 源
```

### 2.1 memory.md 格式

```markdown
# @global

## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV
记忆库数据固定放 ~/.v2mem

# @project:demo

## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAW
构建默认 CGO_ENABLED=0
```

约束：

- 两级标题定作用域：`# @global` 或 `# @project:<name>`；
- 每条 `## <date> · <id>` + 下一行正文；
- 正文 ≤30 Unicode 字符、单行、UTF-8；不满足则拒绝写入；
- ID 是 26 字符 Crockford Base32（ULID 风格），写入方生成。

**为什么不用 frontmatter/YAML**：30 字符正文不需要结构化字段；标题行已承载全部元数据，
人读时噪声最小。解析器对未知语法**报错而非忽略**，避免静默丢条目。

### 2.2 写入原子性

- 文件锁（平台相关：flock / LockFileEx）+ 同目录临时文件 + `rename`；
- 读取-修改-写回在同一把锁内完成，防止丢更新；
- 写入前先 `Parse` 现有文件：解析失败即中止，不覆盖用户手改坏的文件。

### 2.3 索引可重建

`index.Rebuild` 在临时目录构造新库，完整写入并 `fsync` 后才原子替换。
替换前拒绝「索引路径 == memory.md 路径」，防止把真理源覆盖成 SQLite。
索引 schema 只有三张表：`memory_meta` / `fts_memory` / `usage`。

## 3. 中文检索

FTS5 内置分词器对中文都不可用：`unicode61` 把整串汉字当一个词，`trigram` 有 3 字符下限。
因此写入时构造 `content_idx`：每个汉字一个 token + 相邻两字一个 token；查询同样展开，
先做精确（AND）再退化为 OR + BM25。

`scope` 语义：

| scope | 过滤 |
|:---|:---|
| `current` | `project == 当前工程` 或 `project == global` |
| `global` | 只要 global |
| `all` | 全部 |

撤回的记忆（`withdrawn`）不进入索引；`Withdraw` 只改索引，文件里的墓碑由 memory 包负责。

## 4. 写入管线

```
Hook(Stop/PostToolUse/SessionEnd)
  → 规则预过滤（过程/重复/敏感/低价值 → 淘汰区）
  → pending.jsonl（按项目隔离的去重历史，最近 4096 条）
  → 满足 3 条 / 2 小时 → 模型提炼
  → 校验（≤30 字符、单行、非空、去重）
  → memory.md（原子写）→ 索引重建
  → 无法提炼 → eviction.jsonl
```

### 4.1 为什么钩子不直接写记忆

原文包含大量过程叙述与工具噪声；直接入库会让"记忆"退化成日志。
批量提炼让模型在多个候选中比较，判断哪些是持久事实。

### 4.2 失败策略

| 失败 | 处理 |
|:---|:---|
| 模型不可用 / 超时 | 全部候选进淘汰区（`model_unavailable`），不自动重试 |
| 输出不是合法 JSON | 同上（`invalid_output`）→ 保留原文可回放 |
| 单条超过 30 字符 | 进淘汰区（`unsplittable`），不截断 |
| 与已有记忆同 project + 同内容 | 跳过（幂等） |
| pending 超过 500 | 新候选进淘汰区（`pending_overflow`），已有 pending 不淘汰 |

### 4.3 触发点

- `Stop` / `SessionEnd` / `PostToolUse` 捕获后检查；
- `SessionStart` 机会性检查一次（补上"只有一条 closeout、之后没有新事件"的场景）；
- 单次预算 15 秒（宿主钩子通常 20 秒超时）；超时按模型失败处理。

## 4.4 观测口径

`mem observe` 按 ISO 周（本地时区，周一 00:00 起，左闭右开）聚合 `metrics/<day>.jsonl`，
把链路拆成六段并各给一个比率与一句判读：

| 段 | 分子 / 分母 | 数据来源 |
|:---|:---|:---|
| 准入 | 入队候选 / （入队 + 规则丢弃） | `captured` / `filtered` |
| 加工 | 提炼成功 / （成功 + 模型失败） | `distilled` / `model_failures` |
| 记忆 | 提炼成功 / （成功 + 淘汰） | `distilled` / `evicted` |
| 丢弃 | 淘汰 / （成功 + 淘汰） | `evicted` + `eviction_reasons` |
| 读侧 | 有命中检索 / 全部检索 | `effective_hits` / `searches` |
| 同步 | 成功推送 / （成功 + 冲突 + 暂停） | `sync_*` |

每条非 ok 结论都带一个可执行动作。报告同时抽样展示记忆明细与丢弃区样本（各 ≤20 条），
以及本机过程数据体量，用于人工审查与瘦身判断。

观测是**只读**的：它不写 `memory.md`、pending、淘汰区、指标或索引。
指标写入点覆盖钩子捕获、批量提炼、检索（含钩子注入）与同步四处；
缺任何一处，对应段就会恒为 0 —— 那不是「没发生」，而是「没记录」。

## 4.5 健康检查：快检 / 深检

两种检查共用一套结论代码，边界按「能不能出网、能不能写盘」划：

| | 快检（钩子、`mem status`） | 深检（`mem status --deep`） |
|:---|:---|:---|
| 何时跑 | SessionStart 每会话一次，以及每次 `mem status` | 只有两条路径：手工 `mem status --deep`，或钩子按每日条件后台拉起 `mem status --deep --quiet` |
| 允许的动作 | 只读本地文件：`model.json`、`memory.md`、pending、`pipeline-state.json`（连续超时）、索引、metrics、健康状态 | 用真实 prompt 探测 primary（30s）与 fallback（15s），并把结论写状态文件 |
| 模型结论 | 新鲜的深检结论优先；没有则按本地配置推断 —— 只判断「CLI 是否在 PATH」，不猜登录态 | 探测本身：输出必须能过 `ParseFacts` 契约才算可用 |

- **阻断 / 提示之分**：阻断是链路已断（模型不可用或关闭、未配置模型、`memory.md` 不可读、索引缺失、
  记忆为空、候选队列满或严重逾期）；提示是可继续但有隐患（未配 fallback、primary 失败但 fallback 正常、
  连续超时、候选 3 天未提炼、7 天 0 命中、深检过期）。
- **状态文件**：`~/.v2mem/health-state.json`（0600，原子替换）只由深检写入；超过 7 天即过期，
  过期后这份结论整份作废，快检回落到 `model.json` 的本地推断 —— 旧结论不会永久卡住用户，
  但本地配置本身有问题时仍然阻断。`mem setup` 只探测模型，不写这个文件，因此也不会清除 `deep_stale`。
  `~/.v2mem/health/session.json` 只记本会话起点与「补投是否已发」，保证同一结论在一轮会话里只说一次。
- **每日语义**：本地日期变化、距上次深检满 24h、`model.json` 被改过、或上次为阻断已过 1h 时，
  钩子用 `health.lock`（10 分钟 TTL）挑一个会话后台跑 `mem status --deep --quiet`；钩子不等它，
  结论由下一次快检读到。
- **一行文案**：`v2mem 健康 阻断N：<最高优先级标题>。建议：<一句命令>`，≤180 字符；无阻断不注入。
- **CLI 形状**：默认面板后追加健康摘要与第一条建议（无阻断只留摘要）；`--json` 在原六项外新增 `health`
  对象；`--line` 保持原有单行格式不变（GUI 消费方兼容）。

## 5. 规则

`rules.md` 一行一条：

- `*` 开头：全局规则；
- `@project:<name>`：工程规则；
- `drop:<text>`：命中即淘汰的文本规则。

规则引擎只执行**确定性可判定**的部分：内置过程/重复/敏感/低价值分类器 + `drop:` 规则。
普通自然语言规则不猜测执行，而是保留给模型提示词。

补丁形状是 `Add []Rule` / `Remove []string` / `Replace []Replacement`，
其中 Replace 的 From/To 是**完整渲染后的规则行**，避免行号漂移。

## 6. 接入

12 个宿主分三级：`native`（原生 shell 钩子）、`bridge`（官方桥接包）、
`instruction`（写指令块，靠模型遵守）。`mem harness --json` 给出每级的配置落点。

写入纪律：**合并不覆盖**、**幂等**（先摘掉带 `# v2mem` 标记的旧条目）、
**首次备份**（`.v2mem.bak`）、**绝对路径**（宿主环境可能没有用户 PATH）。

MCP 只暴露一个工具 `mem`，用 `action` 区分 search / eviction / rules_* / replay /
memory_apply / closeout / status。工具数量固定，避免模型选择成本随功能增长。

## 7. 同步

`mem sync` 只处理 `store/`：

1. `git add memory.md rules.md` → 有变更则 commit；
2. `git pull --no-rebase --no-commit`；
3. 冲突只在文本层由模型合并；非预期冲突文件或合并失败 → `merge --abort` 并暂停；
4. 成功后 push。

**绝不同步索引或数据库**：它们是本机派生物，且二进制冲突无法合并。

## 8. 安全与隐私

- `model.json` 权限 `0600`；密钥不回显，`--status` 只显示前缀；
- 候选入库前做敏感信息过滤（AK/SK、token、私钥块等模式）；
- 模型外发范围在 `setup` 输出中明示：只有候选正文会发往配置的模型；
- 同步仓库由用户自建、自管；`mem` 不创建远端。

## 9. 已知权衡

| 权衡 | 选择 | 代价 |
|:---|:---|:---|
| 原子性 vs 吞吐 | 单文件锁 + 全量重写 | 每写一条重写整个文件；数千条内可接受 |
| 索引一致性 vs 延迟 | 索引重建在写入后同步做 | 大库重建有毫秒到秒级成本 |
| 提炼质量 vs 延迟 | 批量 3 条 / 2 小时 | 单条记忆最坏延迟 2 小时 |
| 简单 vs 语义合并 | 只做完全重复跳过 | 近义事实可能并存 |
| 跨平台 vs 验证 | 文件锁与原子替换按平台实现 | Windows 只做过交叉编译，未在 runner 实测 |

## 10. 历史

0.1 的 SQLite 主库、观测层、候选裁决、证据链、8 工具 MCP 面已删除。
对应设计文档（`docs/design-*.md`、`docs/acceptance-*.md`）保留为历史记录，不再代表当前实现。
