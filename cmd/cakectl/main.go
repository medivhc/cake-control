// Command cakectl 是 cake-control 的命令行客户端骨架。
//
// 子命令、退出码与参数名以 docs/DESIGN.md §10.4 为准；W-02 只实现
// version/help，其余打印未实现。退出码：0 成功；1 校验/应用失败；
// 2 用法错误；3 数据面不可用；4 需要重启。
package main

import (
	"fmt"
	"os"

	"github.com/medivhc/cake-control/internal/version"
)

const (
	exitOK              = 0
	exitFailed          = 1
	exitUsage           = 2
	exitDataPlaneDown   = 3
	exitRequiresRestart = 4
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage()
		return exitOK
	case "version":
		fmt.Printf("cakectl %s (%s)\n", version.Version, version.Commit)
		return exitOK
	case "state", "link", "autorate", "stats", "events", "audit", "doctor", "db", "policy":
		fmt.Fprintf(os.Stderr, "cakectl: %q 依赖 W-14 的本地客户端接线，尚未实现\n", args[0])
		return exitFailed
	default:
		fmt.Fprintf(os.Stderr, "cakectl: 未知命令 %q\n", args[0])
		usage()
		return exitUsage
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cakectl 控制 cake-control。

用法：
  cakectl policy validate -f home.json
  cakectl policy apply -f home.json --activate
  cakectl state
  cakectl autorate status [--link wan0]
  cakectl doctor
  cakectl db backup --to /var/backups/cake-control.db

退出码：0 成功；1 校验/应用失败；2 用法错误；3 数据面不可用；4 需要重启。
`)
}
