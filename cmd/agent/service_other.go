//go:build !windows

package main

import (
	"fmt"
	"os"
)

// runService is a stub on non-Windows platforms. Linux and macOS run the agent
// under systemd (--user) or launchd respectively (see deploy/install.sh), not
// through this subcommand.
func runService(_ []string) int {
	fmt.Fprintln(os.Stderr, "service 子命令仅在 Windows 上可用（Linux 用 systemd、macOS 用 launchd）")
	return 2
}
