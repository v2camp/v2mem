package main

import (
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/v2camp/v2mem/internal/harness"
)

// cmdInit 是唯一的安装入口：先把文件管线装好（store/、Skill、MCP、可选 Git、
// 可选迁移），再把 hooks 写进所选宿主。两条纪律：
//
//  1. 合并、不覆盖：用户已有的 hook 与无关配置键原样保留（见 hooks_install.go）。
//  2. 幂等：重复执行不累积条目。
//
// 写 hooks 的代码与 uninstall 对称，因此拆到 hooks_install.go 复用。
func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	harnessFlag := fs.String("harness", "", "要接入的宿主，逗号分隔（留空则进入扫描选择）")
	all := fs.Bool("all", false, "不询问，处理全部已检测到的宿主")
	project := fs.String("project", "", "写入该目录的项目级配置（默认写用户级）")
	scope := fs.String("scope", "auto", "auto|global|project|instruction")
	dryRun := fs.Bool("dry-run", false, "只显示将写入的内容，不落盘")
	command := fs.String("command", "", "覆盖 hook 命令（默认用当前二进制的绝对路径）")
	file := fs.String("file", "", "覆盖目标文件路径")
	pipelineName := fs.String("pipeline", "new", "固定为 new；legacy 已删除")
	gitRemote := fs.String("git-remote", "", "可选：为 store/ 配置私有 Git 远端")
	noGit := fs.Bool("no-git", false, "不配置 Git 同步")
	migrate := fs.Bool("migrate", false, "安装后迁移 ~/.v2mem/mem.db")
	jsonOut := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pipelineName != "new" {
		return usageError{msg: "legacy 管线已删除，请移除 --pipeline legacy"}
	}
	switch *scope {
	case "auto", "global", "project", "instruction":
	default:
		return usageError{msg: fmt.Sprintf("未知 --scope %q（可选 auto|global|project|instruction）", *scope)}
	}

	names, err := selectHarnesses(*harnessFlag, *all, *project)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		fmt.Println("已取消，未做任何改动。")
		return nil
	}

	opts := initOptions{project: *project, scope: *scope, fileFlag: *file, command: *command, dryRun: *dryRun}
	// 多选时容忍「某些宿主在当前范围下没有落点」，报告跳过而不是整批失败。
	opts.skipNoPos = len(names) > 1

	hostOnly := strings.TrimSpace(*file) != "" || *scope == "instruction" || *scope == "project" || *project != ""
	var report installReport
	if !hostOnly {
		if !*dryRun {
			report, err = installCore(installOptions{
				Harnesses: names, GitRemote: *gitRemote, NoGit: *noGit, Migrate: *migrate,
			})
			if err != nil {
				return err
			}
		} else {
			report.StoreDir = defaultNewHookPaths().StoreDir
		}
	}

	var skipped []string
	for i, name := range names {
		h, err := harness.Get(name)
		if err != nil {
			return err
		}
		if i > 0 {
			fmt.Println()
		}
		if err := initOne(h, opts); err != nil {
			if errors.Is(err, errSkipUnsupported) {
				skipped = append(skipped, name)
				continue
			}
			return err
		}
	}
	if len(skipped) > 0 {
		fmt.Printf("\n跳过 %d 个（当前范围下没有可写位置）：%s\n", len(skipped), strings.Join(skipped, "、"))
		fmt.Println("如需接入：去掉 --project 写用户级配置，或用 --file 指定落点。")
	}
	if *jsonOut {
		report.Hosts = names
		return printJSON(report)
	}
	if !hostOnly {
		fmt.Printf("\n安装完成：store=%s skill=%s smoke=%s\n",
			report.StoreDir, report.SkillDir, strings.Join(report.Smoke, "/"))
	}
	return nil
}

// selectHarnesses 把 --harness / --all / 交互选择收敛成宿主名列表。
func selectHarnesses(harnessFlag string, all bool, project string) ([]string, error) {
	names := splitList(harnessFlag)
	switch {
	case len(names) > 0 && all:
		return nil, usageError{msg: "--harness 与 --all 不可同时使用"}
	case len(names) > 0:
		return names, nil
	case all:
		return selectAll(project)
	default:
		return promptSelection(project)
	}
}
