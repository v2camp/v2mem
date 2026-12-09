# AGENTS.md

## 任务流程

本仓库的任务在独立 git worktree 中开发（一任务一分支一 worktree，全部建于 `.worktree/` 下），收尾时合入 main 并清理 worktree 与分支。
**合入并清理后，必须询问是否跑 `make build`，并先确认 PATH 上的 `mem` 来源**：`ls -l "$(command -v mem)"`。
仅当它指向主仓库 `bin/mem`（软链或同源来源）时重建才有意义——worktree 里的构建产物它看不到，不重建验证到的就是旧二进制；
curl 发布版或 `make install` 落地的是真实文件，重建仓库不影响验证，应按该机安装方式更新（重跑安装脚本 / `go install`）。
合并提交正文用**真换行**写 `Base: <sha>` / `Gate: <命令 + 结论 + 关键数值>` / `Closes: <任务号>`，并附本分支测试输出尾部；模板与历次门禁留痕见 [`docs/DEVELOPER.md`](./docs/DEVELOPER.md)「合并门禁与留痕」。只列命令名不算留痕。
版本管理规则：发版在 main 打语义化 tag（vX.Y.Z），只打在通过 `make cover-gate` 的提交上。

## 设计权威

判断「该不该做某项改动」时先读 `docs/VALUE.md`（价值主张 + 红线 + 判据）；它与 `README.md` 或 `docs/` 下任何历史文档冲突时，以 `docs/VALUE.md` 为准。

## 测试覆盖率（硬约束，细节见 `docs/DEVELOPER.md`）

1. 口径是**包内视角**：每个包由自己的测试负责，跨包调用不算被调方的覆盖率。
2. 下限**只允许上调**；降标须 `make cover-update FORCE=1`，并在提交信息里写明原因。
3. **新包必须在 `coverage-policy.txt` 登记下限**，门禁拒绝任何未登记的包。

提交前跑 `make cover-gate`（阈值单一真理源：`coverage-policy.txt`）。

## 运行观测（装好之后不再重复检查安装）

1. **安装只校验一次**：首次 / 换机 / 升级宿主或 mem 之后按 `docs/install.md` 安装，
   跑 `scripts/verify-install.sh`，完成 `mem init --harness <宿主>` 与宿主面板确认。
   之后会话交给钩子自动运行（`native`，代码强制，不靠模型自觉）。
2. **稳态运行不干预**：`SessionStart` 注入反思约定 + 最近记忆；`UserPromptSubmit` 按 query 检索；
   `Stop` / `SessionEnd` 落候选。不要为「让它记住」手动塞上下文，也不要为「确认它在跑」每轮查日志。
3. **看一眼就够**：`mem status` 给出沉淀 / 命中 / 淘汰 / 索引 / 模型 / 同步六项 + 阻断/提示；
   有阻断按「建议」那行处理（`mem status --deep` 看逐条详情）。
   `淘汰` 持续增长时先看 `eviction.jsonl` 的 `reason`，不要直接改写入策略。
4. **总开关**：`MEM_NO_AUTOMATION=1` 停自动捕获与提炼（显式 `mem closeout` 仍可写入）。

## 自动记忆写入（v2mem）

1. 钩子只落**候选**；候选经批量提炼后才写进 `memory.md`。“已入库”不等于“已验收”，
   重要结论仍应人工看一眼 `memory.md` 或 `mem search` 的结果。
2. 改模型、提示词或规则后，先看 `mem status` 的沉淀 / 淘汰，再看 `eviction.jsonl` 的原因分布；
   异常时先 `MEM_NO_AUTOMATION=1` 停自动写侧，再改配置。
3. 要改一条已入库记忆：用 MCP 工具 `mem` 的 `memory_apply`（`modify` / `delete`），
   或直接编辑 `store/memory.md` 后重跑一次提炼/迁移触发索引重建。
4. 候选与淘汰区只在**本机**：`pending.jsonl` 上限 500 条，溢出进淘汰区；两份文件都不同步。
5. **同步只同步两个文件**：`mem sync` 只处理 `store/memory.md` 与 `store/rules.md`；
   索引、候选、淘汰区、指标都是本机可再生产物，不要纳入 Git。

## 文档纪律（AI 友好，硬约束）

文档通常会被整体读入 AI 上下文，越长越容易超限、丢弃或稀释关键信息。以下为硬下限之外的硬上限：

1. **入口文档要瘦**：`README.md`、`AGENTS.md` 等入口文件尽量 ≤ 300 行；超过就要把深度内容下沉到 `docs/` 下的专题文档，入口只留链接和一句话摘要。
2. **单文件文档上限**：任何单个 `.md` 不超过 `500 行 / 60KB`。达到或接近该上限时，按主题拆分为 `docs/<topic>.md`，并改指链接。
3. **不在正文里整段内嵌大文件内容**：引述他人、粘贴日志/数据、复述其他文档时，指向原文路径，不要拷贝整段。
4. **路径引用保持可点击**：新增或移动文档后在 README 更新相对链接，避免死链。
5. **新增文档先登记**：新建 `docs/*.md` 时，同步在 README「文档分工」表登记用途，并先确认没有重复的同主题文档。



- Agent Skills（一个文件夹 + `SKILL.md`）已是开放标准，2025-12 发布、2026-10 捐给 Linux 基金会 AAIF。但规范**不规定安装目录**，所以各家扫描路径各不相同。
- `.agents/skills/` 是规范官方客户端指南承认的「广泛采用的跨客户端惯例」，多数主流工具已原生支持。
- **Claude Code 是主流里最显眼的例外**：只读 `.claude/skills/`，不读 `.agents/skills/`——尽管这个标准正是 Anthropic 发起的。
- VS Code/Copilot 要按 harness 分开看，不能笼统说「支持」。

## 逐工具对照

| 工具 | 项目级 skills 目录 | 原生读 `.agents/skills/` | 关键细节 |
|---|---|---|---|
| **Claude Code** | `.claude/skills/` | ❌ | 另有 `~/.claude/skills/`、插件、托管设置、`--add-dir`；**官方支持目录 symlink**，多位置指向同一目标只加载一次 |
| **Codex (CLI/IDE)** | `.agents/skills/` | ✅ | 从 `$CWD` 逐级向上扫到 repo root；用户级 `~/.agents/skills/`、管理员 `/etc/codex/skills`；同名不合并、跟随软链 |
| **Cursor** | `.cursor/skills/` + `.agents/skills/` | ✅ | 兼容 `.claude/`、`.codex/`；子目录 skill 自动限定作用域，支持 `paths` frontmatter |
| **Gemini CLI** | `.gemini/skills/` + `.agents/skills/` | ✅ | 同名时 `.agents/` 优先于 `.gemini/` |
| **VS Code / Copilot** | Copilot: `.github/skills/`；Claude: `.claude/skills/`；Codex: `.agents/skills/` | ⚠️ 部分 | 按所选 harness 分家；已弃用的 Local harness（2027-02 移除）才同时读 `.claude/` 和 `.agents/` |
| **OpenCode** | `.opencode/skills/` + `.claude/` + `.agents/` | ✅ | 需模型调用内置 `skill` 工具 |
| **Zed** | `.agents/skills/` | ✅ | 只在受信任 worktree 加载 |
| **Windsurf / Devin** | `.windsurf/skills/`、`.devin/skills/`、`.agents/skills/` | ✅ | 旧目录仍在兼容 |
| **WorkBuddy** | `.workbuddy/skills/`（CLI 文档写 `.codebuddy/skills/`） | ❌ | 当前会话按 `.workbuddy/skills/` 加载项目 skill |
