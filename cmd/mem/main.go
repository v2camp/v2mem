// Command mem 是 v2mem 的命令行入口（项目名 v2mem，命令 mem）。
//
// 设计要点：
//   - 只用标准库 flag，不加任何依赖，保证 go build 秒级、产物单文件
//   - 默认输出紧凑纯文本（省 token），--json 供 LLM 解析
//   - 工程名默认从当前 git 仓库根推断，让「项目级记忆」自然生效
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const usageText = `v2mem (mem) — 本地文件记忆库

用法:
  mem init --harness <宿主> [...]   安装文件管线、Skill、MCP 与宿主 hooks（幂等）
  mem setup [选项]                  配置模型来源：探测本机 CLI 或写 API 配置
  mem hook [选项]                   宿主钩子入口（读 stdin JSON，输出注入内容）
  mem mcp                           MCP server（stdio，唯一工具 mem）
  mem harness [--json]              只读诊断：各宿主接入层级与配置落点
  mem search "<查询>" [选项]        检索已定记忆（中文单字+双字，BM25）
  mem status [--deep|--json|--line] 沉淀/命中/淘汰/索引/模型/同步状态（--deep 真实探测）
  mem observe [--week YYYY-Www]     按周观测：准入/加工/记忆/丢弃/读侧/同步健康度 + 明细抽样
  mem sync <远端url> [分支]         store/ 跨设备 git 同步（冲突由模型辅助）
  mem migrate [选项]                一次性迁移旧 SQLite memories 到 memory.md
  mem closeout [--summary ...]      记录一次任务收尾候选（供批量提炼）
  mem uninstall --harness <宿主>    移除该宿主里的 v2mem hooks（--all 全部）
  mem help

通用选项:
  --json        JSON 输出（供 LLM 解析）

init 选项:
  --harness <名字>  要接入的宿主，逗号分隔（与 --all 二选一）
  --all             处理全部已检测到的宿主
  --project <目录>  写项目级配置（默认用户级）
  --scope <s>       auto|global|project|instruction（默认 auto）
  --file <路径>     显式指定落点（.md 视为指令级，其余视为 hooks 配置）
  --command <命令>  覆盖 hook 命令（默认当前二进制绝对路径）
  --dry-run         只显示将写入的内容，不落盘
  --git-remote <u>  可选：为 store/ 配置私有 Git 远端
  --no-git          不配置 Git 同步
  --migrate         安装后迁移 ~/.v2mem/mem.db
  --pipeline <p>    固定为 new（legacy 已删除；保留参数仅作显式拒绝）

search 选项:
  --limit <n>       返回条数（默认 10）
  --project <p>     限定工程（默认不限）
  --scope <s>       current=项目+全局；global=只要全局；all=跨工程（默认 all）

observe 选项:
  --week <id>       ISO 周标识 YYYY-Www（默认当前周）
  --samples <n>     记忆与丢弃区各展示条数（默认 20，上限 20）
  --json            JSON 输出（供 LLM 解析）

sync 选项:
  --no-push         只合并不推送（调试/测试用）
  --no-ai           冲突时不调用模型，直接失败保留现场

migrate 选项:
  --db <path>       旧库路径（默认 ~/.v2mem/mem.db）
  --store <dir>     Markdown 存储目录（默认 ~/.v2mem/store）
  --index <path>    重建索引路径（默认 ~/.v2mem/index/mem.db）
  --model-config <p> 模型配置（默认 ~/.v2mem/model.json）
  --dry-run         只读预演：不调用模型、不备份、不写文件

hook 选项:
  --event <e>       session-start|prompt-submit|pre-compact|post-tool-use|stop|session-end（默认从 stdin 推断）
  --harness <h>     指定宿主，项目目录按其注入的环境变量取（默认依次尝试）
  --max-chars <n>   注入字符预算（默认 1200）

示例:
  mem init --harness workbuddy
  mem search "记忆库 数据 路径"
  mem status --json
`

// knownSubcommands 是子命令的**唯一清单**。
//
// 单一出处：usage 文本、指引护栏、以及任何需要枚举子命令的地方都从这里取。
var knownSubcommands = []string{
	"init", "setup", "hook", "mcp", "search", "status", "observe", "harness",
	"sync", "migrate", "uninstall", "closeout", "help",
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// run 是 main 的可测形态：吃掉 os.Args[1:]，返回进程退出码。
// 0 成功（含 --help）；2 用法错误（未知子命令、未定义或写错的 flag）；1 其余业务错误。
func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usageText)
		return 2
	}
	err := dispatch(args)
	if err == nil {
		return 0
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var usage usageError
	if errors.As(err, &usage) {
		fmt.Fprintf(os.Stderr, "%s\n\n%s", usage.msg, usageText)
		return 2
	}
	if isFlagUsageError(err) {
		fmt.Fprintln(os.Stderr, "错误:", err)
		return 2
	}
	fmt.Fprintln(os.Stderr, "错误:", err)
	return 1
}

// usageError 是用法级错误的哨兵：退出码 2，并附带完整 usage。
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// isFlagUsageError 按文案前缀识别 flag 包的解析错误。ContinueOnError 下
// flag/flag.go 产出的这些字符串是稳定的，比给每个子命令包一层错误类型更省。
func isFlagUsageError(err error) bool {
	msg := err.Error()
	for _, p := range []string{
		"flag provided but not defined",
		"bad flag syntax",
		"flag needs an argument",
		"invalid value",
	} {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

func dispatch(args []string) error {
	var err error
	switch args[0] {
	case "init":
		err = cmdInit(args[1:])
	case "setup":
		err = cmdSetup(args[1:])
	case "hook":
		err = cmdHook(args[1:])
	case "mcp":
		err = cmdMCP(args[1:])
	case "harness":
		err = cmdHarness(args[1:])
	case "search":
		err = cmdSearch(args[1:])
	case "status":
		err = cmdStatus(args[1:])
	case "observe":
		err = cmdObserve(args[1:])
	case "sync":
		err = cmdSync(args[1:])
	case "migrate":
		err = cmdMigrate(args[1:])
	case "uninstall":
		err = cmdUninstall(args[1:])
	case "closeout":
		err = cmdCloseout(args[1:])
	case "help", "-h", "--help":
		fmt.Print(usageText)
		return nil
	default:
		return usageError{msg: "未知子命令: " + args[0]}
	}
	return err
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// detectProject 从当前目录向上找 .git，用仓库根目录名作工程标记。
func detectProject() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return detectProjectAt(wd)
}

// detectProjectAt 是 detectProject 的显式目录版本。
// 钩子场景必须用它：宿主通过环境变量或 stdin 给出的项目目录
// 未必等于进程的工作目录。
func detectProjectAt(wd string) string {
	dir := wd
	for i := 0; i < 32; i++ {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return filepath.Base(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Base(wd)
}
