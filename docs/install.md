# 整体安装与接入（v2mem）

本文是 v2mem **唯一的安装/接入文档**：装二进制 → 配模型 → 初始化 → 宿主面板确认 →
安装后校验 → 回滚。

原则：**不绕过宿主面板**。`mem` 能写配置文件，但"写入 ≠ 已启用"；
每个宿主的信任/开关动作必须由你在面板完成。

---

## 1. 装二进制

```bash
# 发布版（推荐）
curl -fsSL https://raw.githubusercontent.com/v2camp/v2mem/main/scripts/install.sh | bash

# 国内网络
export GOPROXY=https://goproxy.cn,direct

# 常用参数（写在 bash -s -- 之后）
#   --dir ~/bin        安装目录（默认 ~/.local/bin）
#   --version vX.Y.Z   指定版本
#   --from-source      跳过下载，浅克隆 main/tag 后构建
```

预编译文件名：`mem-<os>-<arch>`（darwin / linux 的 amd64、arm64，另有
`mem-windows-amd64.exe`），同 Release 附 `checksums.txt`。
下载失败时回退源码构建（需要本机有 `git` 与 `go`）。

开发态：

```bash
make build
ln -sf "$PWD/bin/mem" "$(go env GOPATH)/bin/mem"
```

> 两条路径会互相覆盖：`make install` 会在 `$GOPATH/bin` 写真实文件，覆盖软链。
> 处于 git worktree 时，软链要指向该 worktree 的 `bin/mem` 才能验证分支代码。

### 1.1 确定 `mem` 的来源

```bash
type -a mem
ls -l "$(command -v mem)" 2>/dev/null
```

只保留一种来源：发布版实文件 / 开发软链 / `go install`。

---

## 2. 配模型（必需）

批量提炼需要模型。v2mem 不内置密钥，优先复用本机已登录的 CLI：

```bash
mem setup            # 按白名单探测 claude / codex / cursor-agent / gemini / copilot / qoder / codebuddy / traecli
mem setup --status   # 只读：看当前来源、密钥前缀、是否开启自动提炼
mem setup --mode api # 改用 API（key 只写入 0600 的 model.json，不走环境变量）
mem setup --mode off # 关闭自动提炼（钩子仍捕获候选，但不调用模型）
mem setup --undo     # 回退到上次写盘前的配置
```

写盘前会做一次**真实契约 dry-run**：用 `pipeline.ProbePrompt()` 打模型，
返回必须能被 `pipeline.ParseFacts` 解析。不通过就不写配置。

**外发范围**：只有 pending 候选正文会发往该 CLI 所连的远端或你配置的 API。
`memory.md`、索引、指标都不外发。

---

## 3. 初始化

```bash
mem init --harness <宿主>      # 推荐：只对你确认装了的宿主执行
mem init --all                 # 处理全部已检测到的宿主（可能产生空接入）
mem init --dry-run             # 只看会写什么
```

`init` 做四件事：

1. 创建 `~/.v2mem/store/`（`memory.md`、`rules.md`）、`index/`、`metrics/`、内置 Skill；
2. 安装宿主 Skill 与 MCP 配置（WorkBuddy / Cursor 写 JSON，其余走面板）；
3. 合并写入 hooks（幂等、不覆盖用户配置、首次备份 `<文件>.v2mem.bak`）；
4. 四项冒烟：Skill 可读、MCP 单工具可列、Hook 可注入、模型可用。

常用变体：

```bash
mem init --harness claude --dry-run
mem init --harness codex --scope instruction --project .
mem init --harness claude --file /path/to/settings.json
mem init --harness workbuddy --git-remote git@github.com:me/v2mem-store.git
mem init --harness claude --migrate     # 安装后迁移 ~/.v2mem/mem.db
```

### 3.1 `●` 不等于装好

`mem harness` 的 `●` 只代表**配置目录存在**；卸载后的残留目录也会显示 `●`。
只对能对上号的宿主执行 `init`：

| 宿主 | 真装证据（任一） |
|:---|:---|
| TraeCode / TraeWork | `/Applications/Trae CN.app`（或国际版）、`trae` CLI |
| WorkBuddy | `/Applications/WorkBuddy.app`、运行中的 WorkBuddy 进程 |
| CodeBuddy | `CodeBuddy.app` 或 `codebuddy` CLI（`~/.codebuddy` 不算） |
| Codex | `codex` CLI |
| Cursor | `Cursor.app` 或 `cursor` CLI |
| Claude Code | `claude` CLI |
| Qoder 系 | `qoder` CLI 或应用包 |

---

## 4. 宿主面板确认

| 宿主 | 完成动作 |
|:---|:---|
| Claude Code | 首次使用 hooks 时确认信任；`claude mcp add v2mem -- mem mcp` 或项目 `.mcp.json` |
| Codex | 确认 trust；`~/.codex/config.toml` 的 `[mcp_servers.v2mem]` |
| Cursor | Hooks 面板确认；`~/.cursor/hooks.json` 已由 `init` 写入 |
| WorkBuddy | `~/.workbuddy/mcp.json` 已写；到连接器页「添加 MCP → 保存 → 信任」 |
| TraeCode / TraeWork | 打开 Hooks 总开关，选「本地自动运行」 |
| CodeBuddy | 在面板审核 hooks |
| Qoder / QoderWork | 重启宿主 |
| DeepSeek Harness | 安装 `dsh-hooks-claude-code` 桥接包 |

**没有面板确认 = 未完成接入。** 配置写进去了但宿主不执行，是静默失败。

---

## 5. 安装后校验

```bash
mem status                 # 六项计数 + 健康摘要（阻断 / 提示）
mem harness --json         # 各宿主落点
bash scripts/verify-install.sh          # 只读一致性校验
bash scripts/verify-install.sh --preflight   # 安装前冲突审查
```

`verify-install.sh` 的判据分四组（`--json` 输出同一 ID 集合）：

| ID | 判据 | ID | 判据 |
|:---|:---|:---|:---|
| **A0** | `jq` 可用（缺失则结构化检查降级） | **B5** | 用户规则里是否有 hooks/记忆禁令 |
| **A1** | `mem` 可执行、`status` 可读 | **C0** | 所选宿主有 app/CLI 证据 |
| **A2** | PATH 落点：软链有效 / 真实文件 / 悬空 | **C1** | 宿主配置里是否有 v2mem 条目 |
| **A3** | 安装来源是否唯一 | **C2** | hooks 事件是否齐全 |
| **A4** | 数据目录可写且不在同步盘 | **C3** | MCP 是否声明、是否错配/禁用/缺 `type` |
| **A5** | hooks 指向的 `mem` 是否与当前同源 | **C4** | WorkBuddy 连接器是否已批准 |
| **B1** | 宿主是否已有其它 hooks（注入重复风险） | **C5** | 宿主面板确认清单 |
| **B2** | `disableAllHooks` 是否为 true | **D1** | 运行态：索引与模型是否就绪 |
| **B3** | 是否有同名 MCP 指向别的命令 | | |
| **B4** | 同一事件是否重复挂载 v2mem | | |

`FAIL` 必须处理；`WARN` 观察；`INFO` 可忽略。`--runtime` 时 D1 会读 `mem status --json`。

### 5.1 确认钩子真的在跑

1. 新开一个宿主会话；
2. 提一个明显需要记忆的问题；
3. 看 `~/.v2mem/pending.jsonl` 是否出现候选，或 `mem status` 的「沉淀」是否增长。

钩子失败只写 stderr，不会中断会话；宿主通常把钩子 stderr 收在日志里。

---

## 6. 升级

```bash
# 发布版
curl -fsSL …/install.sh | bash

# 开发态
git pull && make build
```

升级后重跑 `mem init --harness <宿主>`：条目按 `# v2mem` 标记就地替换，不会翻倍。
`memory.md` 格式向后兼容；索引在新版本首次写入时自动重建。

---

## 7. 卸载

```bash
mem uninstall --harness <宿主>   # 摘掉该宿主的 v2mem 条目
mem uninstall --all              # 所有宿主
```

只删除带 `# v2mem` 标记的 hooks 与指令块，不动用户自己的配置。

数据目录不会自动删除：

```bash
# 确认不再需要后（不可逆）
rm -rf ~/.v2mem
```

如需保留记忆，先备份 `~/.v2mem/store/memory.md` 与 `rules.md`。

---

## 8. 故障排查

| 现象 | 检查 |
|:---|:---|
| `mem init` 报"未检测到可用模型" | 先 `mem setup`；或 `mem setup --mode api` |
| 钩子没有任何输出 | `mem harness` 确认落点；`mem init --dry-run` 看命令是否绝对路径；宿主面板是否启用 |
| 检索总是空 | `mem status --json` 看是否报 `index_missing`（索引文件缺失，本地快检即能判定，不用出网）；默认面板只给计数与第一条建议，不列条目；再查索引是否 `ready`、`memory.md` 是否有条目、引擎是否只注入了 3 条。`--deep` 是真实模型探测，只用来验 primary/fallback 可用性 |
| 候选一直不进正式记忆 | 未满 3 条且未等满 2 小时；或模型不可用（看 `eviction.jsonl` 的 `model_unavailable`） |
| `mem sync` 暂停 | 冲突未被模型解决；看 `git -C ~/.v2mem/store status`，处理后重跑 |
| WorkBuddy 不调用 MCP | 连接器页未信任；`command` 需要绝对路径 |

---

## 9. 多机

1. 每台机器各自安装 `mem` 与模型配置；
2. 第一台：`mem init --harness <宿主> --git-remote <私有仓库>`；
3. 其余机器：clone 该仓库到 `~/.v2mem/store`，再 `mem init`（会识别已有 `.git`）；
4. 日常 `mem sync <远端>`；冲突由模型合并，失败则保留现场。

不要同步 `~/.v2mem/index`、`pending.jsonl`、`eviction.jsonl`、`metrics/`。
