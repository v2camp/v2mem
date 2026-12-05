> **历史文档**：本文描述 v2mem 0.1 的 SQLite 主库架构，相关代码已在 0.2 删除。
> 当前实现见 [DESIGN.md](./DESIGN.md)、[VALUE.md](./VALUE.md) 与 [README.md](../README.md)。

# 准入判定（`mem judge`）

> 目标：把「候选积压」从人工按钮变成自动判定，同时不让未经矩阵校验的推测直接改主库。
> 判据权威：[`VALUE.md`](./VALUE.md) §4「梦的产出不回写主库」及其例外三条。
> 相关：[`design-write-governance.md`](./design-write-governance.md)（三态与矩阵）、[`ops-watch.md`](./ops-watch.md) §3 R8、
> [`design-period-artifacts.md`](./design-period-artifacts.md)（7 天保留与周期样本）。
>
> **P4 后的实际行为**：自动 judge 由「最老 pending 满 1 天」触发（24h 冷却），
> 子进程默认带 `--apply-reject --apply-accept`，自动 accept/reject，接受项写成
> **未审核记忆**；accept 仍必须过提交矩阵（Conflict / Defer 保留）。人工后审核用
> `mem review ls` / `confirm|correct|withdraw|restore`，按 `mem review rollback --model-tag` 整批回滚。
> 本文保留判定器实现细节：理由码、模型/CLI 接入、数据观测。

## 1. 为什么是判定，不是抽取

候选积压的成因不是「判断不了」，是「没人点按钮」：本机实测 74 条候选里 22 条被拒、51 条挂着，
`rationale` **全空**。抽取（蒸馏）已经能自动产出候选，缺的是最后一步的取舍。

因此判定器的职责被收窄成一句：**只回答「这条要不要」，不回答「这条该怎么写」**。
后者是蒸馏的活，混进来会让两层判据互相遮蔽。

## 2. 权限边界：自动 accept 仍过提交矩阵

判定器沿用 `internal/commit/policy.go` 的矩阵，不新造一套。P4 后矩阵打开
`AllowModelAuto`，模型可以自动 accept，但授予必须经过与人工相同的 CAS、幂等键、
证据绑定与冲突/延迟守卫：

| 判据 | 行为 |
|:---|:---|
| `kind ∈ {fact, task}` | 通常直接 `auto_commit` |
| `kind ∈ {pitfall, preference, decision}` | 矩阵允许时自动 accept；不允许时 `Defer`，不强行写 |
| `scope ∈ {global, cross_project}` / `project` 为空 | 同样过矩阵；全局类错误面大，回滚优先级最高 |
| `ActionConflict` / `ActionDefer` | 保留，不为了消灭 pending 强行写入 |
| reject | 任何类都可自动 reject；候选与证据保留，可 `review requeue` 回捞 |

模型只输出结构化 verdict + 闭集理由码，不直接写库；接受项落未审核记忆，人工后审核兜底。

## 3. 自动裁决与落库（P4 后）

```bash
mem judge                                # 手动调试：不加 apply 只写 verdict，不改 status
mem judge --apply-reject --apply-accept  # 自动子进程的固定 argv
```

- 自动子进程由 `judgeArgs` 固定带两个 apply；这是产品默认路径，不再需要额外授权。
- 判定数据落 `candidates.judge_verdict` / `judge_model`（含 prompt 版本），`rationale` 记理由码。
- accept 走 `JudgeAutoCommit` 的 `Matrix{AllowModelAuto:true}`，Defer/Conflict 只记裁决；
  reject 走 `JudgeReject`；两者都写 `model_tag` 供按版本回滚。
- 接受项写入 `memories` 时标记未审核，并写 `provenance.model_tag` / `prompt_hash` / `actor`；
  即使 7 天后 `commit_decisions` 被清理，`review rollback --model-tag` 仍能按归因回滚。
- 回滚：`mem review rollback --model-tag <judge_model>` 同时撤自动记忆与 Judge reject
  （候选回 pending），人工后续动作过的跳过。
- 每轮只取 `judge_verdict=''` 的 pending；判定器不承担调度/GC/提交权限。

## 3.1 积压触发（配好模型后自动开，可一键关）

判定走网络，不能靠「记得去跑」。挂在写侧事件末尾按**最老 pending 年龄**触发。

**开关有两层，环境变量不再是唯一入口**：

| 入口 | 默认 | 作用 |
|:---|:---|:---|
| `model.json` 的 `auto_spawn` | 开（有模型配置时） | 三态：缺省=开，显式 `false`=关，`mode=off`=关。`mem setup` 写显式值；升级后老配置只要有可用模型就默认开 |
| `MEM_JUDGE_SPAWN` | 未设 | 显式总闸：`1` 强制开（脚本/CI），`0` 强制关（GUI 宿主无法 export 时的退路）。其它值退回文件判断 |
| `MEM_JUDGE_MIN_PENDING` | 20 | **单批上限**，不再参与触发判断；一次最多判 20 条 |
| `MEM_JUDGE_TRIGGER_AGE` | 24h | 最老未判定 pending 满该年龄才触发；非法或 ≤0 回默认，远小于 7 天保留期 |
| `MEM_JUDGE_COOLDOWN_H` | 24 | 冷却小时数。一个会话能 Stop 几十次，没有冷却等于每轮都跑 |

默认开启不等于每次 Stop 都跑：仍受 24h 触发年龄 / 24h 冷却约束。20 条只是单批上限。
`auto_spawn` 开的是「跑判定」；落库仍由 `JudgeReject` / `JudgeAutoCommit` 的矩阵与冲突守卫决定。

- 只挂 `Stop` / `SessionEnd`。**读路径（PromptSubmit / SessionStart）永不触发**——判定要走网络，
  进了注入链路就直接违约。
- 拉起后不等：`startMemProc` 是 detach 的子进程，钩子立即返回；失败写 `~/.v2mem/spawn.log`。
- 先写 `~/.v2mem/judge-state.json`（上次拉起时间）再 spawn：宁可少跑一次，
  也不要因写状态失败而反复重跑。
- 判定条数取 `--limit`（默认 20）：一次只清一批，避免单次调用把上下文撑爆。

## 3.2 批量准出（已下线，历史）

`mem batch` 及其 `--plan` / `--rollback` / `--reject-judged` 已下线：它的前提是
「AI 出方案、人给授权」，与 P4 后「自动判定 + 事后复核」相反。回滚由
`mem review rollback --model-tag` 承接；被 judge reject 的候选走单条
`mem review requeue <candidateID>`（或 `review restore <memoryID>`）回捞重判。

## 4. 理由码是语料，不是日志

`reason` 是闭集（`durable` / `process_narrative` / `transient_state` / `payload_residue` /
`no_generalizable`）。自由文本无法聚合，也挡不住提示词漂移。
它的第二个用途是**规则沉淀的输入**：同一理由码出现频次足够高时，才谈把它降级成正则/结构判据。

## 5. 模型接入：配置文件优先，环境变量次之

`~/.v2mem/model.json`（权限建议 `chmod 600`）：

```json
{
  "provider": "deepseek",
  "model": "deepseek-flash",
  "api_key": "sk-...",
  "base_url": "https://api.deepseek.com/v1"
}
```

| 优先级 | 来源 | 场景 |
|:---|:---|:---|
| 1 | `--provider` / `--model` | 临时换模型试一次 |
| 2 | `model.json` | 常态；定时任务不继承交互 shell 环境，只有文件是确定性输入 |
| 3 | `DEEPSEEK_API_KEY` / `DEEPSEEK_BASE_URL` 等环境变量 | 文件没配时的兜底 |
| 4 | `auto`（本地 ollama → openai） | 都没配时 |

- **DeepSeek 走 OpenAI 兼容协议**（`/chat/completions`），只是 base 与 model 名不同；
  代码里复用同一个 `completeOpenAI`，没有第二套客户端。
- 模型名留空且 `provider=deepseek` 时默认 `deepseek-flash`，**不会**落到 ollama 的 `qwen2.5:7b`。
- 密钥写文件而不是走命令行参数：命令行会进 shell history，文件不会。
- 候选正文会发往该端点，这是 `VALUE.md` §4 例外的边界——所以 `provider` 必须显式配，
  不允许「没配就随便挑一个远端」。

- **CLI 路径（`mode=cli`）**：`mem setup` 探测本机已登录的 CLI 后写 `{"mode":"cli","cli":"claude","model_tag":"…"}`。
  优先级上，显式 `--provider` 仍最高；否则 `mode=cli` 压过表中的环境变量与 `auto`（优先级 3/4）。
  `cli` 字段只存白名单名（`claude` / `codex` / `cursor-agent` / `gemini` / `copilot` / `qoder` / `codebuddy` / `traecli`），不存命令串、不拼参数——模板内置在二进制里，
  避免 `model.json` 变成任意命令执行入口。`judge_model` 记 `cli:<name>@<version>+tpl<ver>@judge-v2`
  （如 `cli:claude@2.0.1+tpl1@judge-v2`）：版本取 CLI `--version` 首行，探测不到记 `unknown`，不编造。
- **CLI 工具边界**：claude/codebuddy 用 `--tools ""` 全禁，copilot 用空 `--available-tools`，codex/trae 用只读沙箱，
  gemini 用 plan 只读，qoder 用非交互默认拒绝 + `--max-turns 1`；cursor 官方没有硬禁工具开关，
  `--mode ask` + `--sandbox enabled` 只是只读倾向，标为受限支持。
- **已知不兼容（不进白名单）**：`freebuff` 虽然免费，但厂商声明它是 TUI-only、没有 headless / `-p` 输出模式，
  stdin 被管道接入时仍渲染全屏 alternate buffer，无法满足「prompt 进 / 纯文本出」的 `runCLI` 契约。
  它只登记在「已识别但不支持」里：`mem setup` 探测到会点名说明原因并给替代路径，**不写盘**。
  不做 PTY 兜底——stdout 是 ANSI 全屏，既判断不了一次回答何时结束，也无法可靠提取 JSON，
  放进来等于让 dry-run 这道唯一闸门失效。
- **CLI 路径是 `VALUE.md` §4 例外 (a) 的降级**：隔离维度从「模型版本」变成「CLI + 模板版本」。
  同一个 CLI 升级后可能静默换模型，所以 `mem review stats` 必须按该 tag **分段看**
  confirm/correct/withdraw 与 restore 率，不拿旧 tag 的样本给新 tag 背书。

## 6. 数据与观测

| 项 | 位置 |
|:---|:---|
| 判定结果 | `candidates.judge_verdict` / `judge_model` / `rationale` |
| 落库记忆 | 走 `CommitAccept`，来源 `distill-accept`；`provenance` 记 `model_tag` / `prompt_hash` / `actor`，记忆标未审核 |
| 复核 | `mem review ls` 一屏四态；`confirm\|correct\|withdraw\|restore` 记 `commit_decisions`；`review rollback --model-tag` 整批回滚 |
| 审计 | `event=candidate-judge`：`provider` / `count` / `mode`（auto apply）；接受/拒绝落 `commit_decisions` |
| 巡检 | `mem review stats` + pending 积压/最老年龄；judge 会改 status（accept/reject） |

**R8 口径**：pending 下降可以因 judge accept/reject、人工复核或 GC 过期；判据以**最老 pending 年龄**
为主，不再把 6/16 条当作唯一阈值（见 [`ops-watch.md`](./ops-watch.md)）。

## 7. 未做（按顺序，且都有前置条件）

1. **规则沉淀**：需要 ≥50 条带理由码的裁决，先攒语料。产出形态拟为
   `~/.v2mem/admission.jsonl` + dry-run 计数，转正看误杀率（分母来自抽样复核，不是 dry-run 自己）。
2. **判定器级回滚命令**：`mem review rollback --model-tag` 已能按记忆 provenance 撤销自动采纳与
   Judge reject；仍缺独立的 `mem judge --rollback`，属便利封装，不是正确性前置。
3. **R8 增列**：准确率进 detail，需同步改 `docs/ops-watch.md` 与脚本两处。

## 8. 已知限制

- 没有可用模型时（`auto` 落空、或 `deepseek` 缺 key），判定器明确报「不可用」而不是
  「判定 0 条」——后者会被误读成「候选都干净」。
- 一次调用判一批（默认 20 条），批量大会稀释注意力；超长候选正文截断到 600 rune。
- 模型看不到全库，判不了「这条是否与已有记忆重复」；去重仍由 `ux_cand_hash` 与采纳时的
  overwrite 判定负责，判定器不参与。
