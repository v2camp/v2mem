# Checklist

> 验证方式：`make test`、`make cover-gate`、`make test-watch`、`make test-e2e`（GitHub 不可达时用本地 `insteadOf`）全绿；另做了同周期重复 close、插入新超期数据、样本写失败、备份失败、隐私假 key 等定向用例。

## 产物边界

- [x] 周期标识按 ISO 周、本地时区生成，跨年/时区边界用例通过
- [x] `~/.v2mem/periods/` 目录存在且权限为 0700，文件权限为 0600
- [x] `mem maintain --stage=close` 是幂等的：无新数据时同周期重复执行字节稳定
- [x] 同周期后续新增的超期数据会在下一次 close 被删除，处置计数累加而不是清零
- [x] 周期关闭失败时零删除、不写 `period_closed`
- [x] `--dry-run` 零写、零删，并输出将写入/将删除的计数
- [x] 第 1 类 `memories` 行不被 7 天规则删除（含 withdrawn / superseded 历史）
- [x] active 记忆口径正确：不包含 withdrawn、superseded、expired
- [x] 周期指标文件包含观测/提案/候选/判定/采纳/复核/积压/延迟/通过数/处置清单
- [x] 周期指标不依赖 `audit.jsonl` 的 accept/reject 事件来统计 judge 产物
- [x] 周期样本文件为明文，一周一个文件，人可读
- [x] 样本来源至少覆盖 unsure、自动 accept 后人工 withdraw/correct、自动 reject 后人工 restore、conflict/defer、failed/quarantined/withdrawn
- [x] 样本按 id 去重、按时间排序；超出上限有溢出计数
- [x] 空周期也会写文件并注明"本周期无样本"

## 7 天保留

- [x] `TransientRetention = 7d` 是中间数据保留的唯一来源（store 定义，cmd 复用；无其他 7 天字面量）
- [x] observations / candidates / commit_decisions / read_traces / distill_runs 默认 7 天
- [x] quarantined / withdrawn 候选在样本写成功后才删除，不再永久保留
- [x] 完成 Bundle / plans / enhance / spool/dead-letter / spawn.log / audit 轮转 7 天
- [x] backup 只保留最近 1 代且不超过 7 天
- [x] 8 天前的中间数据被删、7 天内的保留；`memories` 不受影响
- [x] 样本写失败时，超过 7 天的源数据也不删
- [x] 休眠超过 7 天唤醒后，先关闭最老周期再删，超期如实记录

## 准入与复核

- [x] judge 不再以"全局 pending ≥20"作为唯一触发条件
- [x] 低量工程（每天少量、累计不足 20）能在 7 天内被判定
- [x] 模型不可用时候选不被静默删除，并在指标/样本中体现
- [x] `review ls` 的 pending 包含 `judge_verdict='unsure'`
- [x] `review requeue` 支持 unsure
- [x] 被 judge reject 的候选可单条回捞
- [x] 摘要查询包含 `actor IN ('judge','model-auto')`，默认 judge 路径有样本

## 归因与回滚

- [x] 自动采纳时 `model_tag` / `prompt_hash` / `actor` 写入 `memories.provenance`
- [x] 删除 `commit_decisions` 后仍能按 `model_tag` 回滚
- [x] 人工已确认/修正的记忆不被批量回滚
- [x] `review rollback --dry-run` 的 matched/skipped 与实际一致

## 安全清理

- [x] `read_traces.raw_query` / `focus_query` 不含明文密钥
- [x] `review correct --content` / `review withdraw --reason` 写入前打码
- [x] 周期指标/样本文件不含明文密钥
- [x] 假 key 用例覆盖上述四条路径
- [x] 备份轮转不会让已清理的中间数据长期留存（≤7 天）

## 观测与文档

- [x] R15 改为 pending 年龄阈值（3 天/6 天）
- [x] R17 改为未消费证据年龄阈值（3 天/7 天）
- [x] R8 以最老 pending 年龄为主，不再只用 6/16 条
- [x] `docs/ops-watch.md` 与 `scripts/watch-v2mem.sh` 两处一致
- [x] `make test-watch` 全绿
- [x] README / design-data-lifecycle / design-admission / AGENTS 更新为 7 天与 3 类产物
- [x] 本次触碰文档均 ≤500 行（README 300、design-data-lifecycle 499、新 design-period-artifacts 199、ops-watch 447）；既有的 `docs/design-capture.md` 510 行未在本次范围，另行处理

## 门禁

- [x] `make test` 全绿
- [x] `make cover-gate` 达标（TOTAL 84.7% ≥ 83%）
- [x] `make test-watch` 全绿（100/100 + sync）
- [x] `make test-e2e` 全绿（本地 insteadOf 镜像）
- [x] 没有新增未登记的 Go 包（仅改 cmd/mem、internal/store）
- [x] 钩子仍不阻断宿主，读路径延迟无回归（R3 口径）
- [x] 合入时提交正文须包含 `Base` / `Gate` / `Closes` 与测试输出尾部（本次未提交，按仓库规则在合入时填写）
