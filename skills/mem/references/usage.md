# v2mem mem 工具参数

所有 action 都通过 MCP 工具 `mem` 调用，形如：

```json
{"action":"search","input":{"query":"同步目录","scope":"current","limit":5}}
```

## search

- `query`：必填，检索词。
- `project`：可选，限定工程。
- `scope`：`current`（默认）/ `global` / `all`。
- `limit`：默认 10。

## eviction

- `project`、`reason`：可选过滤。
- `limit`：默认 50。

## rules_propose / rules_apply

- `request`：必填，JSON 编码的规则补丁。
- 补丁字段：`add`、`remove`、`replace`。
- `rules_propose` 不写文件；`rules_apply` 校验后写文件并保留 `rules.md.bak`。

## replay

- 由规则回放任务实现：传入选中样本，返回救回 / 误收 / 误拒。

## memory_apply

- 由记忆补丁任务实现：传入 `modify`、`merge` 或 `delete` 补丁。

## closeout

- `summary`：必填。
- `project`：默认当前工程。
- `session`、`source`：可选。

## status

- 无参数，返回沉淀 / 命中 / 淘汰与索引、模型、同步状态。
