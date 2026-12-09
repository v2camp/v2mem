---
name: mem
description: v2mem 唯一记忆入口。当用户说「查记忆」「之前怎么定的」「上次踩过什么坑」「记忆」「mem-chat」「看看淘汰区」「反思记忆规则」「回放规则」「更新记忆」时使用；统一调用 MCP 工具 mem。
---

# v2mem

这是 v2mem 的唯一用户入口。不要创建第二套记忆命令，也不要直接读写记忆文件；所有操作都调用 MCP 工具 `mem`。

## 何时使用

- 用户问过去的决策、踩过的坑、上次做到哪、项目偏好。
- 用户说「mem-chat」「看看淘汰区」「规则怎么调」。
- 用户想回放规则、更新规则或修正记忆。
- 任务收尾需要声明 closeout。

## Action 映射

| 用户意图 | MCP `mem` action |
|:---|:---|
| 查正式记忆 | `search` |
| 看淘汰区 | `eviction` |
| 提出规则补丁 | `rules_propose` |
| 应用规则补丁 | `rules_apply` |
| 回放规则 | `replay` |
| 修正 / 合并 / 删除记忆 | `memory_apply` |
| 任务收尾 | `closeout` |
| 看指标状态 | `status` |

## 检索

1. 先判断当前上下文是否已有答案；已有就不要重复检索。
2. 需要历史时调用 `mem` 的 `search`，默认 `scope=current`。
3. 有命中就引用记忆正文；无命中就如实说明没有记录，不要编造。

## mem-chat

1. 用 `eviction` 查看淘汰区。
2. 让模型同时选择「可能值得保留」和「明确应淘汰」两类样本。
3. 用 `rules_propose` 生成补丁，先展示差异。
4. 用户明确同意后，调用 `rules_apply`。
5. 调用 `replay` 回放选中样本，报告救回、误收、误拒和样本 ID。
6. 不要自动把回放结果写进正式记忆。

## 收尾

任务完成时优先调用 `mem` 的 `closeout`，summary 写本次任务的 durable 结论。工具不可用时，在回复末尾输出 `V2MEM_REFLECT`，由 Hook 兜底捕获。

## 边界

- 不直接编辑 `memory.md`、`rules.md`、`pending.jsonl` 或 `eviction.jsonl`。
- 不把进度汇报、工具过程、密钥或一次性状态写进记忆。
- 不自动重试模型失败；失败内容由淘汰区保留。
- 详细参数见 `references/usage.md`。
