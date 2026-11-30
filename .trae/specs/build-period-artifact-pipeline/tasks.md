# Tasks

> 实施顺序按"先写、后删"排列：任何删除能力上线前，周期文件必须已经能稳定写出并通过校验。
> 所有任务均为最小实现；不新增 Go 包，不删除兼容命令，不建设 RSI 引擎。

- [x] Task 1: 定义周期与保留常量
  - [x] 增加周期标识（ISO 周，本地时区）与 `periods/` 目录（0600 / 0700）
  - [x] 定义单一常量：`TransientRetention = 7d`；`MetricsRetention = 8 periods`；`SamplesRetention = 4 periods`
  - [x] 定义周期文件命名：`<period>.metrics.md`、`<period>.samples.md`
  - [x] 验收：纯函数单测覆盖跨年周、时区边界、非法周期

- [x] Task 2: 周期指标查询
  - [x] 从 DB 聚合：观测、提案、候选、judge accept/reject/unsure、自动采纳、人工 confirm/correct/withdraw、rejected/failed/quarantined、active/withdrawn/superseded/expired 记忆、pending 积压与最老年龄
  - [x] 读侧指标：检索次数、空命中率、p50/p95（优先 `read_traces`，不再依赖 `audit.jsonl`）
  - [x] 复用 `mem eval flow` 的通过数，只读
  - [x] 验收：用固定夹具断言每个计数；`active` 不包含 withdrawn/expired；事件数改为 distinct 实体数

- [x] Task 3: 周期样本抽取
  - [x] `judge_verdict='unsure'`
  - [x] 自动 accept 后人工 withdraw / correct
  - [x] 自动 reject 后人工 restore（依赖 Task 9）
  - [x] matrix `ActionConflict` / `ActionDefer` 与低置信理由码
  - [x] 每个样本生成自包含字段：时间、工程、类型、候选/记忆 id、模型 verdict/理由/model_tag、人工动作/理由、正文、证据摘要
  - [x] 去重（候选/记忆 id）、按时间排序、单周期上限与溢出计数
  - [x] 验收：夹具覆盖 unsure、不同意见、conflict/defer 各至少一条；同一 id 重复抽取只出现一次

- [x] Task 4: 周期明文写入器
  - [x] 指标模板与样本模板（Markdown，明文，人可读）
  - [x] 原子写：同目录 tmp + rename，权限 0600
  - [x] 空周期也写文件并注明"本周期无样本"
  - [x] 所有文本再过一次 `scrub`；假 key 用例断言文件中不出现明文
  - [x] 验收：同一周期重复写结果稳定；写入失败不留下半截文件

- [x] Task 5: `mem maintain --stage=close`（第一阶段只写不删）
  - [x] 把 `close` 加入 `maintain` 阶段清单与固定顺序（建议在 `gc` 之前）
  - [x] 支持 `--dry-run`：只输出将写入文件与将删除的计数，零写
  - [x] 成功后写 `period_closed` 标记；失败不写
  - [x] 报告里增加 `period`、`metrics_written`、`samples_written`、`disposed` 字段
  - [x] 验收：临时库跑 close 后两个文件存在且计数与夹具一致；dry-run 前后文件/行数不变

- [x] Task 6: 周期关闭触发
  - [x] 在 `Stop` / `SessionEnd` 增加 detach 触发，24h 冷却，复用 `startMemProc` 与 `MEM_NO_AUTOMATION` 总闸
  - [x] 增加 `close-state.json`（调度状态，不写库）
  - [x] 读路径（`SessionStart` / `PromptSubmit`）不执行关闭，只保留已有轻量提示
  - [x] 文档补充：已有 12h 定时任务可改为 `mem maintain --stage=close`（只写作业，不与只读 watch 混跑）
  - [x] 验收：冷却窗口内只拉起一次；关闭失败不阻断宿主；无会话时可由定时任务补跑

- [x] Task 7: 7 天保留与清理
  - [x] `GCCandidates` 改为 7 天；包含 `quarantined` / `withdrawn`（样本写入成功后才允许删）
  - [x] `GCObservations` / `GCAudit` / `GCTerminalBundles` / `GCCommitDecisions` 默认改为 7 天
  - [x] 文件侧：plans 7 天、backup 1 代/7 天、spool/dead-letter 7 天、enhance 7 天、spawn.log 7 天、audit 轮转 7 天
  - [x] `close` 只有在指标/样本写成功后才调用清理；失败则保留
  - [x] 更新 `retention_test.go` 等断言（quarantined/withdrawn 不再"永不 GC"）
  - [x] 验收：夹具中 8 天前的中间数据被删、7 天内的保留；`memories` 行不受影响；dry-run 零删

- [x] Task 8: 7 天内的准入触发
  - [x] `maybeSpawnJudge` 从"全局 pending ≥20"改为"最老 pending 年龄 ≥ 1d"（20 只作为单批上限）
  - [x] 保留 24h 冷却与 `MEM_NO_AUTOMATION`
  - [x] 覆盖低量用例：每天 2 条、累计不足 20 条时仍能在 7 天内判定
  - [x] 验收：假时钟单测；30 天不回退；模型不可用时候选不被静默删

- [x] Task 9: 复核队列与回捞
  - [x] 摘要查询包含 `actor IN ('judge','model-auto')`
  - [x] `review ls` 的 pending 包含 `judge_verdict='unsure'`
  - [x] `review requeue` 支持 unsure
  - [x] 给被 judge reject 的候选增加单条回捞（`review restore <candidateID>` 或 `review requeue`）
  - [x] 验收：默认 judge 路径造一条记忆后摘要非空；unsure 可 requeue 并重判；rejected 可单条回捞

- [x] Task 10: 归因前移与回滚
  - [x] 自动采纳时把 `model_tag` / `prompt_hash` / `actor` 写入 `memories.provenance`
  - [x] `review rollback --model-tag` 优先按记忆 provenance 找目标，`commit_decisions` 作为补充
  - [x] 人工已确认/修正的跳过规则不变
  - [x] 验收：删除 `commit_decisions` 后仍能按 model_tag 回滚；人工确认的记忆不被回滚

- [x] Task 11: 安全清理
  - [x] `read_traces.raw_query` / `focus_query` 写入前打码或只存脱敏摘要
  - [x] `review correct --content` / `review withdraw --reason` 写入前打码
  - [x] 周期指标/样本写入器统一再打码
  - [x] 验收：假 key 用例覆盖 read_traces、review correct、review withdraw、周期文件

- [x] Task 12: `mem setup` 真实告知
  - [x] 说明自动 judge 会 accept/reject 并写入未审核记忆
  - [x] 给出 `review rollback --model-tag` 回退命令
  - [x] 删除已退役的 `mem judge --stats` 指路
  - [x] 验收：文案单测固定"apply"语义

- [x] Task 13: 巡检与文档同步
  - [x] R15 改为 pending 年龄 >3 天 / >6 天；R17 改为未消费证据 >3 天 / >7 天；R8 以年龄为主
  - [x] `docs/ops-watch.md` 与 `scripts/watch-v2mem.sh` 两处同改，更新 `scripts/test-watch*.sh`
  - [x] README / `design-data-lifecycle.md` / `design-admission.md` / AGENTS.md 更新：7 天、周期文件、3 类产物
  - [x] 验收：`make test-watch` 全绿；文档超 500 行的文件按 AGENTS.md 拆分

- [x] Task 14: 验证与门禁
  - [x] 单测：周期、指标、样本、关闭、保留、隐私、回滚、准入触发
  - [x] 临时 HOME 端到端：造一周期数据 → close → 断言两文件 + 删除范围 + 记忆未受影响
  - [x] `make test`、`make cover-gate`、`make test-watch`、必要的 `make test-e2e`
  - [x] 覆盖率：不新增包；若新增，登记 `coverage-policy.txt`
  - [x] 验收：门禁全绿；提交正文记录 `Base` / `Gate` / `Closes`

# Task Dependencies

- Task 2、3 依赖 Task 1
- Task 4 依赖 Task 2、3
- Task 5 依赖 Task 4
- Task 6 依赖 Task 5
- Task 7 依赖 Task 3、4、5（样本必须先写成功）
- Task 8 可与 Task 2–5 并行，但必须在 Task 7 上线前完成
- Task 9 可与 Task 2–5 并行；Task 3 的 rejected 回捞来源依赖 Task 9
- Task 10 必须在 Task 7 删除 `commit_decisions` 前完成
- Task 11 必须在 Task 4 写文件前完成
- Task 12、13 可与主线并行，Task 13 依赖 Task 7 的阈值确定
- Task 14 最后执行
