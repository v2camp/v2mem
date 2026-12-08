# v2mem 批量提炼长度上限与健康检查设计

- 日期：2026-12-08
- 状态：待批准
- 关联：`docs/DESIGN.md`、`docs/VALUE.md`、`docs/design-eval.md` §15、`internal/pipeline`、`cmd/mem/panel.go`
- 范围：批量提炼的读取上限；`mem status` 的快检与 `--deep` 深检；钩子每日首检与一行触达

## 1. 问题

三件事叠在一起，导致 2026-12-07 出现「123 批模型失败、398 条候选整批淘汰、`memory.md` 为空、278 次检索零命中」：

1. 一次 judge 把队列里全部 pending 拼成一个 prompt，没有长度上限。队列硬上限 500 条，候选内容本身没有长度上限（4 KiB 只约束淘汰记录），最坏情况不可估；整批共享 15 秒预算，越大越容易整批超时。
2. 模型不可用时，失败是**整批原子淘汰**，没有「先少读一点」的降级。
3. 用户没有稳定入口知道「模型登录掉了、fallback 没配或不可用、记忆为空」；`mem status` 只显示计数，不判健康。

## 2. 目标与非目标

### 目标

- 一次 judge 读入的 pending 原始内容不超过 **200,000 个 Unicode 字符**；超出的部分留在队列，下一轮再消费。
- `mem status` 默认给出**本地快检**：阻断项、提示项、一句可执行建议；毫秒级、不出网。
- `mem status --deep` 给出**真实可用性**：primary 与 fallback 各打一次最小 prompt，验证到「能解析」而不只是「连得上」。
- 工作会话跨日或距上次深检 ≥24h 时，后台异步深检；结果通过钩子注入一行到对话。
- 关机/无会话自然跳过；不引入 cron / LaunchAgent。

### 非目标

- 不做自动修复：不自动登录、不自动写 key、不自动切模型、不改 `model.json`。
- 不做定时任务；不承诺自然日覆盖。
- 不按 token 计量，不做模型上下文估算。
- 不重命名 `mem status`，不新增 MCP action。
- 不把健康检查结果写进记忆库或审计流水。

### 反目标（即使功能「能用」也算失败）

- 健康检查阻塞 `SessionStart` 或让钩子非 0 退出。
- 把「fallback 配置存在」当成「fallback 可用」上报。
- 因为健康检查失败而淘汰候选。
- 在状态文件、日志或注入文本里出现 API key、Cookie、记忆正文。

## 3. 方案与取舍

| 方案 | 做法 | 取舍 |
|:--|:--|:--|
| **A（选用）** | 快检并入 `mem status`；`--deep` 做真实探测；状态写 `health-state.json`；钩子读缓存 + 异步拉起 | 命令面不增；`status` 从计数面板升级为「计数 + 判定」；`--line` / `--json` 可保持兼容 |
| B | 新增独立 `mem health`，`status` 不动 | 语义更干净，但多一个命令、多一套文档与 MCP 入口；与「一个入口看一眼」冲突 |
| C | 定时任务跑深检写报告，钩子只读 | 关机即漏；设计已把定时任务定为弱保证，与需求 4 冲突 |
| D | 把 `status` 重命名为 `health` | 26 处引用、MCP `status` action、GUI `--line` 都要迁移；只改名字不改能力，收益低 |

选 A。若将来 `status` 的职责继续膨胀，再加 `mem health` 作为别名，不做一次性重命名。

## 4. 设计

### 4.1 读取上限：200k 字符

新增常量与读取函数（`internal/pipeline` 或 `internal/memory`，实现时二选一，倾向 `internal/memory` 以便复用锁）：

```go
const (
    MaxPendingChars      = 200_000 // 窗口预算；单条消息不可分割，可独占并超出
    MaxPendingCandidates = 500 // 与 pendingLimit 一致；超时后按窗口状态下调
)

type PendingWindow struct {
    Candidates []Candidate
    Total      int // 队列总条数
    Read       int // 本次读入条数
    Skipped    int // 留给下一轮的条数
    Chars      int // 本次读入的原始字符数
}

func ReadPendingWindow(path string, maxChars, maxCandidates int) (PendingWindow, error)
```

口径：

- 预算按 **pending.jsonl 原始行字符数**计，含 JSON 语法与换行，等价于 `wc -m` 的文件长度；不按 token、不按 prompt 展开后的长度估算。
- **严格逐行读取**：用 `bufio.Reader.ReadString('\n')` 逐行取，不用带固定 token 上限的 `bufio.Scanner`。每一行是一条完整消息，**不拆分、不截断、不做字符级切分**。
- 加入下一行会超 `maxChars` 或条数达到 `maxCandidates` 时停止；若此时窗口为空，**单独读入这一行**——允许这一条超过 200k。200k 是窗口预算，不是单条消息的硬上限。
- **两个上限必须同时存在**：500 条短候选总字符可能远低于 200k，只按字符限等于没限；条数上限负责延迟，字符上限负责体量。
- 不做 `oversize` 淘汰：长消息保留原文，独占一个窗口；由 §4.1.1 的超时机制决定是否等待下一轮。
- 仍统计总条数，供触发判断与 `Skipped` 展示；不把未读部分解析成 `Candidate`。
- FIFO：先读最老的；剩余部分仍在队首，下一轮继续，不会饿死。
- 200k 只约束**原始消息字符**；prompt 模板的固定开销（`- id= project= content=` 每条约 40 字符）不重复计入，与「按文件长度」的口径一致。`buildPrompt` 不做二次裁剪，避免把已读消息丢掉。

#### 4.1.1 超时：留队并缩小窗口

超时与「模型不可用」分开处理：`context.DeadlineExceeded` 是瞬态，不淘汰候选。

- 状态文件 `~/.v2mem/pipeline-state.json`（0600，原子写）：
  ```json
  {"window_chars": 200000, "window_candidates": 500, "timeout_streak": 0, "next_attempt_at": ""}
  ```
- 超时：本次窗口**不淘汰**，候选留在 pending；`window_chars` 与 `window_candidates` 同时减半（下限 20,000 字符 / 1 条），`timeout_streak++`，`next_attempt_at = now + 10m`（退避，避免每个钩子都撞一次）。
- 成功：两个窗口值恢复 200,000 / 500，`timeout_streak=0`，清空 `next_attempt_at`。
- 连续 3 次超时：健康快检增加 `model_slow` 提示（不阻断），建议检查模型/网络；窗口维持下限继续尝试。
- 单条消息本身超过 200k 时，窗口已到 1 条下限，减半不再生效；连续超时只报 `model_slow`，候选继续留在 pending，**不淘汰、不截断**。
- 非超时错误（认证失败、CLI 缺失、输出不可解析）仍走现有整批淘汰，并进入 `model_unusable` / `invalid_output`；这条边界要在测试里锁死。
- 若 `next_attempt_at` 未到，本轮直接跳过，不调用模型。

流水线改动：

- `ShouldTrigger` 仍用**总条数**与最老年龄判断（3 条或 2 小时）；`next_attempt_at` 未到则跳过。
- 窗口大小取 `pipeline-state.json` 的 `window_chars` / `window_candidates`，默认 200,000 / 500。
- 触发后只处理 `PendingWindow.Candidates`；`Report` 增加 `Skipped` 与 `TimedOut`。
- 超时：窗口留队，按 §4.1.1 缩小并退避；**不淘汰**。
- 非超时失败：只淘汰本次窗口，剩余候选保留。未登录不再一次清空整个队列。
- 成功/失败后由现有写回逻辑移除已处理项；下一轮自然读到剩余部分。

### 4.2 健康模型

新增 `internal/health` 包（需在 `coverage-policy.txt` 登记下限），只做判定与状态读写，不碰记忆库。

#### 快检（`mem status` 默认，纯本地）

输入：`model.json`、PATH 上的 CLI、`pending.jsonl` 元信息、`memory.md`、最近 7 天 metrics、`health-state.json`。

| 代码 | 条件 | 级别 |
|:--|:--|:--|
| `model_off` | `mode=off` | 阻断 |
| `no_model_config` | `mode=cli` 但 CLI 不在 PATH，且未配置 API fallback；或 `mode=api` 但缺 provider/key | 阻断 |
| `cli_missing` | CLI 不在 PATH，但 API fallback 已配置 | 提示 |
| `model_unusable` | 深检新鲜，primary 失败且 fallback 未配置或也失败 | 阻断 |
| `memory_empty` | `memory.md` 0 条，且 7 天内有淘汰、有检索 | 阻断 |
| `data_unreadable` | `memory.md` 存在但解析失败 | 阻断 |
| `pending_overflow` | pending 条数 ≥ 500（新候选已被 `pending_overflow` 淘汰） | 阻断 |
| `pending_overdue` | 最老 pending ≥ 7 天 | 阻断 |
| `index_missing` | 7 天内有检索、索引文件缺失，且 `memory.md` 非空 | 阻断 |
| `primary_failed_fallback_ok` | 深检 primary 失败、fallback 成功 | 提示 |
| `no_fallback` | 深检新鲜且 primary 可用，但未配 API fallback | 提示 |
| `pending_aging` | 最老 pending 3–7 天 | 提示 |
| `deep_stale` | 无深检记录，或 `checked_at` 超过 7 天 | 提示 |
| `model_slow` | `pipeline-state.json` 的 `timeout_streak` ≥ 3 | 提示 |
| `zero_hits` | 7 天内有检索、命中为 0，`memory.md` 非空且索引 ready | 提示 |

阈值依据：7 天是中间数据保留上限；500 是 `pendingLimit`；3 天沿用 `observe` 的 pending 提示线。快检不猜认证状态——CLI 在 PATH 上只说明「可执行」，是否登录由深检回答。

权威优先级：深检对 `model_*` 负责，快检对本地数据负责。`checked_at` 超过 7 天时，旧深检的 `model_unusable` **降级为 `deep_stale` 提示**，不再阻断；状态文件损坏同样降级，不让一个过期结果永久卡住。深检新鲜时，其结论覆盖快检对模型的推断。

#### 深检（`mem status --deep`）

1. `mode=off` 时**不探测、不拉起**，直接记 `model_off` 阻断；off 的语义是停止一切外发，健康检查不能例外。
2. primary 解析必须与流水线共用同一个函数：`cfg.CLI` 非空且在 PATH 上就用它，否则退回 `ProbeAll()` 首个。现状 `NewFallbackFromConfig` 恒用 `ProbeAll()[0]`、忽略 `cfg.CLI`，健康报告与真实调用会不一致；本次一并修掉。
3. primary 用 `pipeline.ProbePrompt()` 调一次，超时 **30 秒**（CLI 冷启动常超过 8 秒，`mem setup` 的 dry-run 基线是 60 秒）；要求 `pipeline.ParseFacts` 可解析。
4. fallback 已配置时同样调一次，超时 **15 秒**；未配置则记 `configured=false`，不调用。
5. 结果写 `~/.v2mem/health-state.json`（0600，原子替换），并打印完整诊断。
6. 深检**只写状态文件**，不写 `memory.md`、`pending.jsonl`、`eviction.jsonl`、索引。

状态结构（不含密钥）：

```json
{
  "version": 1,
  "checked_at": "2026-12-08T03:00:00Z",
  "duration_ms": 4200,
  "primary": {"source": "codebuddy", "model_tag": "codebuddy@2.188.0+tpl2", "ok": false, "error": "Authentication required", "ms": 3000},
  "fallback": {"configured": true, "provider": "deepseek", "model": "deepseek-chat", "ok": true, "error": "", "ms": 900},
  "blocking": [{"code": "model_unusable", "detail": "primary 与 fallback 均失败"}],
  "warnings": [{"code": "no_fallback", "detail": "未配置 API fallback"}],
  "suggestions": ["终端运行 codebuddy 后 /login"]
}
```

错误字符串截断到 200 字符；写入前做一次 key 脱敏（若错误里回显了 key）。

#### 建议文案（一句，可执行）

| 阻断/提示 | 建议 |
|:--|:--|
| `model_unusable` / `no_model_config` | `终端运行 codebuddy 后 /login；或 mem setup --mode api --provider deepseek 配 fallback` |
| `cli_missing` | `mem setup --mode cli` 重新探测；或在用 API fallback 期间忽略 |
| `model_off` | `确认是否有意关闭；要恢复跑 mem setup --mode cli，或 --mode api --provider deepseek` |
| `no_fallback` | `mem setup --mode api --provider deepseek`（会先用真实 prompt 验证 key，通过才写盘） |
| `memory_empty` | `先修模型，再重跑 mem migrate；用 mem observe 看丢弃原因` |
| `pending_overflow` / `pending_overdue` | `mem observe 看积压；下一轮提炼会按 200k 分批消费` |
| `data_unreadable` | `先备份 ~/.v2mem/store/memory.md，再检查文件格式` |
| `model_slow` / `deep_stale` | `mem status --deep 复验；持续慢先查网络，或配 API fallback` |

钩子只取**最高优先级的一条**：`model_unusable > model_off > no_model_config > data_unreadable > memory_empty > index_missing > pending_overflow > pending_overdue`。

### 4.3 CLI 形态

```text
mem status                 # 六项计数 + 健康摘要（快检，不出网）
mem status --deep          # 真实探测 primary/fallback，写状态并打印详情
mem status --deep --quiet  # 只写状态，供钩子后台调用
mem status --json          # 原字段不变，新增 health 对象
mem status --line          # 保持六项一行，GUI 契约不变
```

示例输出：

```text
沉淀 0 ｜ 命中 0 ｜ 淘汰 28 ｜ 索引 ready ｜ 模型 ready ｜ 同步 off
健康 阻断 2 ｜ 提示 1
建议 终端运行 codebuddy 后 /login；或 mem setup --mode api --provider deepseek 配 fallback
```

`--json` 的 `health` 对象：

```json
{"checked_at":"...","stale":false,"blocking":[{"code":"...","detail":"..."}],"warnings":[],"suggestions":["..."]}
```

`--line` 不追加健康文本；`docs/VALUE.md` 的「一行输出足够」不被破坏。

### 4.4 钩子集成

#### SessionStart

1. 跑快检（纯本地，目标 <10ms）。
2. 读 `health-state.json`；若有阻断，生成一行（≤180 字符）并**前置**到注入内容。这一行**独立于检索命中有无**：即使本次没有记忆命中，也要单独输出。
3. 注入预算仍为 1200 字符；超预算时先截断记忆条目，健康行最后才截。
4. 满足任一条件时后台拉起 `mem status --deep --quiet`：`checked_at` 缺失；本次会话的本地日期与 `checked_at` 不同；距上次 ≥24h（跨夜长会话兜底）；`model.json` 的 mtime 晚于 `checked_at`（配置刚改过）；上次为阻断且距上次 ≥1h（恢复复验）。不靠「快检看起来恢复了」来猜认证状态。
5. 拉起前用 `~/.v2mem/health.lock` 的 `O_EXCL` 抢锁；锁超过 10 分钟视为陈旧可覆盖。子进程 `Start()` 后 `Release()`，不 `Wait()`。
6. 写 `~/.v2mem/health/session.json`：`{session_id, started_at, surfaced}`，供 UserPromptSubmit 判断。

#### UserPromptSubmit

1. 若 `health-state.json` 的 `checked_at` 晚于本会话 `started_at`，且存在阻断、`surfaced=false`：把同一行前置到本次检索注入，写回 `surfaced=true`。
2. 其余情况不注入；不重复刷屏。

#### 失败纪律

- 快检/深检/写状态任何失败只写 stderr，钩子仍返回 0。
- 深检失败不淘汰候选、不改 `model.json`、不清 pending。
- 注入行不含记忆正文、项目内容、key、token。

### 4.5 每日语义

- 用「工作会话的本地日期」触发：本次会话日期与 `checked_at` 的本地日期不同，或距上次 ≥24h（跨夜兜底）。
- 不按自然日零点排程；没有会话就没有检查，关机多天只在下次工作时跑一次，不补历史。
- 异常恢复不靠猜：`model.json` 改动，或距上次阻断 ≥1h，下一次会话补一次深检，不等 24h。
- 并发会话只允许一个深检进程；锁竞争时后来者直接跳过。

### 4.6 改动清单

| 文件/包 | 改动 |
|:--|:--|
| `internal/memory/queue.go` | 新增 `ReadPendingWindow`、`PendingWindow`（逐行读，不拆消息） |
| `internal/pipeline/pipeline.go` | 使用窗口读取；`Report.Skipped` / `TimedOut`；不再做 prompt 二次裁剪 |
| `cmd/mem/pipeline_trigger.go` | 读写 `pipeline-state.json`；超时留队、窗口减半、10 分钟退避 |
| `internal/pipeline/model.go` / `internal/distill/modelconfig.go` | 统一 primary 解析（尊重 `cfg.CLI`）；`mode=off` 不外发 |
| `internal/health/`（新） | 快检规则、深检、状态读写、建议映射 |
| `cmd/mem/panel.go` | `Status` 增加 `Health`；`--deep` / `--quiet`；`--line` 不变 |
| `cmd/mem/hook_capture.go` | SessionStart 注入健康行、异步拉起、会话标记；UserPromptSubmit 补投 |
| `coverage-policy.txt` | 登记 `internal/health` 下限 |
| `README.md` / `AGENTS.md` / `docs/DESIGN.md` / `docs/install.md` | 更新 `mem status` 说明；不加新命令名 |
| MCP `status` | 返回体新增 `health`，action 名不变 |

### 4.7 测试

- `ReadPendingWindow`：未超预算全读；恰好 200k；中文多字节；条数上限先到；单条超过 200k 时独占窗口且内容逐字节不变；剩余条数与字符数正确；长行不被 `bufio.Scanner` 的 token 上限截断。
- 流水线：只处理窗口、剩余留在队列；非超时失败只淘汰窗口；超时**不淘汰**、字符与条数同时减半、退避生效、成功后恢复 200k / 500；`Report.Skipped` / `TimedOut` 正确。
- 健康规则：各代码一条表驱动用例；阻断/提示优先级；过期深检降级；`mode=off` 不探测；primary 解析尊重 `cfg.CLI`。
- 状态文件：原子写、0600、错误脱敏、损坏时快检降级为 `deep_stale` 而非崩溃。
- 钩子：健康行不超预算；深检失败仍 exit 0；同日不重复拉起，跨日或 ≥24h 才拉起；锁竞争只跑一个。
- CLI：`--line` 输出逐字节不变；`--json` 原字段不变、新增 `health`。
- 门禁：`make test`、`make cover-gate`、相关包覆盖率不低于登记下限。

## 5. 兼容与回滚

- `mem status --line` 与现有 `--json` 字段保持兼容；新增字段只增不改。
- 不重命名、不删除任何现有命令；`mem setup` 不动。
- 回滚只需撤掉钩子里的健康行与 `--deep` 拉起；`health-state.json` 可安全删除。
- 若 `internal/health` 出现 bug，`mem status` 默认输出退化为原六项 + `健康 未知`，不影响计数。

## 6. 留给实现者的决定

- `ReadPendingWindow` 放 `internal/memory` 还是 `internal/pipeline`：倾向前者，复用现有文件锁与 JSONL 读取。
- 健康行具体措辞与截断长度（建议 ≤180 字符）。
- 会话标记单文件还是按 session id 分文件：单文件足够，已知多会话并发时后者更稳。
- 是否为 `--deep` 增加 `--timeout` 覆盖；默认 primary 30s / fallback 15s，先不做覆盖参数。

## 7. 验收

1. 造 500 条 pending、总字符 >200k：一次只处理不超过 200k 的窗口，剩余仍在队列，下一轮继续。
2. 模拟 15s 超时：窗口内候选**不淘汰**，字符与条数上限同时减半，10 分钟内不重试；成功后恢复 200k / 500。
3. 造一条 >200k 的候选：单独成窗、内容逐字节不变；超时只报 `model_slow`，不淘汰、不截断。
4. 断开 codebuddy 登录：`mem status` 显示阻断与登录建议；`--deep` 能区分 primary 失败与 fallback 可用。
5. 配好 fallback 后：`--deep` 显示 primary 失败、fallback 成功，级别为提示而非阻断。
6. 首次会话触发异步深检；同一会话的下一次提问能看到结果，且只出现一次。
7. 关机一天后首次会话：只跑一次深检，不补跑历史自然日。
8. `mode=off`：不探测、不拉起、不外发。
9. 钩子在深检超时、状态文件损坏、锁竞争下均返回 0，宿主无感。
