# eval/sandbox —— 发布门禁用的合成夹具

`make eval-gate` 读的是这个目录，不读 `~/.v2mem`。

- `seed.jsonl`：合成记忆（`layer=memory`）。测试把它们写进临时 `memory.md`，
  重建派生索引后跑查询；正文虚构，不含个人信息。
- `recall.gold.jsonl`：查询与 gold（内容 sha256 前 12 位）。口径见 `test/eval`：
  Recall@5 宏平均，门槛读 `eval-policy.txt` 的 `recall5_min`。
- `layer=observation` 的行不参与检索：0.2 没有观测层。

`test/eval` 计算 gold 前缀时用 `sha256(content)` 的前 12 位十六进制，夹具无需改写。

个人标注放 `gold/`，不参与发版。
