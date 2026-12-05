package main

import (
	"flag"
	"fmt"

	"github.com/v2camp/v2mem/internal/harness"
)

// cmdHarness 是只读诊断面：列出各宿主的接入层级、配置落点与 MCP 方式。
// 它不是旧业务命令 —— 安装校验（scripts/verify-install.sh）用它把「宿主名」
// 映射到真实配置路径，避免脚本里出现第二份路径清单。
func cmdHarness(args []string) error {
	fs := flag.NewFlagSet("harness", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(harness.All())
	}
	fmt.Println("v2mem 支持的宿主接入方式（● = 检测到本机已安装）")
	fmt.Println()
	for _, h := range harness.All() {
		mark := " "
		target := "（无配置文件，见说明）"
		if existing := h.ExistingGlobalConfigs(); len(existing) > 0 {
			mark = "●"
			target = existing[0]
		} else if len(h.GlobalConfig) > 0 {
			target = harness.ExpandHome(h.GlobalConfig[0])
		} else if len(h.Instruction) > 0 {
			target = h.Instruction[0]
		}
		fmt.Printf("  %s %-16s %-11s %s\n", mark, h.Name, h.Tier, target)
	}
	fmt.Println()
	fmt.Println("native      = 事件触发即执行，代码强制")
	fmt.Println("bridge      = 通过官方桥接包复用他家的 hook 协议")
	fmt.Println("instruction = 无原生钩子，只能把指令写进会话级文件靠模型遵守")
	fmt.Println()
	fmt.Println("接入：mem init --harness <名字>；卸载：mem uninstall --harness <名字>")
	return nil
}
