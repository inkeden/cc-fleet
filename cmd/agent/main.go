// Command cc-fleet-agent runs on each machine and connects outbound to the
// cc-fleet hub (see docs/PROTOCOL.md section 4).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"ccfleet/internal/agent"
	"ccfleet/internal/discover"
	"ccfleet/internal/events"
)

func main() {
	// Internal and management subcommands dispatch before flag parsing.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "rec":
			// PTY proxy that records a session's input and output into the
			// local spool (wraps platform-created sessions to catch local keys).
			os.Exit(runRec(os.Args[2:]))
		case "hook":
			os.Exit(runHook(os.Args[2:]))
		case "codex-notify":
			os.Exit(runCodexNotify(os.Args[2:]))
		case "hooks":
			os.Exit(runHooks(os.Args[2:]))
		case "service":
			// Windows service management (install/uninstall/run). On
			// non-Windows this prints a clear "Windows-only" message.
			os.Exit(runService(os.Args[2:]))
		}
	}

	hub := flag.String("hub", os.Getenv("CCF_HUB"), "hub URL: ws://, wss://, http:// or https:// (env CCF_HUB)")
	token := flag.String("token", os.Getenv("CCF_TOKEN"), "agent token (env CCF_TOKEN)")
	poll := flag.Duration("poll", agent.DefaultPoll, "session discovery interval")
	screenPreview := flag.Bool("screen-preview", true, "preview screen sessions by briefly attaching an invisible display of the\nwindow's exact size every 20s (no resize, nothing shown to other displays);\n--screen-preview=false disables it")
	eventAddr := flag.String("event-addr", eventAddr(), "loopback address for the Claude/Codex event port (env CCF_EVENT_ADDR)")
	version := flag.Bool("version", false, "print version and exit")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: cc-fleet-agent --hub ws://host:8787 --token <token> [--poll 3s] [--screen-preview=false]\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	// Sessions created by the agent (tmux server, screen, attach clients)
	// inherit its environment; keep the token out of every user shell.
	os.Unsetenv("CCF_TOKEN")
	if *version {
		fmt.Println("cc-fleet-agent", agent.Version)
		return
	}
	if *poll < 500*time.Millisecond {
		log.Fatalf("--poll must be at least 500ms")
	}

	a, err := agent.New(agent.Config{
		HubURL:        *hub,
		Token:         *token,
		Poll:          *poll,
		Backend:       agent.PlatformBackend(discover.Options{NoScreenPreview: !*screenPreview}),
		RecordDir:     agent.DefaultRecordDir(),
		EventAddr:     *eventAddr,
		EventSpoolDir: agent.DefaultEventSpoolDir(),

		EventPortFiles: events.PortFiles(*eventAddr),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent:", err)
		flag.Usage()
		os.Exit(2)
	}
	log.Printf("cc-fleet-agent %s starting, hub %s", agent.Version, a.URL())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
	log.Printf("cc-fleet-agent stopped")
}

// runRec implements the `rec` subcommand: a PTY proxy that records a wrapped
// command's input and output. Usage:
//
//	cc-fleet-agent rec [--session ID] [--spool DIR] -- <cmd> [args...]
func runRec(args []string) int {
	fs := flag.NewFlagSet("rec", flag.ContinueOnError)
	session := fs.String("session", os.Getenv("CCF_REC_SESSION"), "session ID to tag recorded events with (env CCF_REC_SESSION)")
	spool := fs.String("spool", "", "recording spool dir (default: the agent's state dir)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: cc-fleet-agent rec [--session ID] [--spool DIR] -- <cmd> [args...]\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	argv := fs.Args()
	if len(argv) == 0 {
		fs.Usage()
		return 2
	}
	os.Unsetenv("CCF_TOKEN")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := agent.RunRec(ctx, agent.RecConfig{
		SpoolDir: *spool,
		Session:  *session,
		Argv:     argv,
		Logf:     log.Printf,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent rec:", err)
	}
	return code
}

// eventAddr is the event port address: CCF_EVENT_ADDR, else the default.
func eventAddr() string {
	if v := os.Getenv("CCF_EVENT_ADDR"); v != "" {
		return v
	}
	return events.DefaultEventAddr
}

// hookPort finds the event port of this system user's agent.
func hookPort() (events.Port, error) { return events.ReadPort(os.Getenv("CCF_EVENT_ADDR")) }

// runHook implements `cc-fleet-agent hook <event>`: it reads the Claude hook's
// stdin JSON, resolves the fleet session from the environment, and POSTs a
// SessionEvent to the local event port. It NEVER writes to stdout (Claude would
// inject it as context), always exits 0, and logs only to stderr. Slow or
// failing posts must not hold up Claude, so errors are swallowed.
func runHook(args []string) int {
	event := ""
	if len(args) > 0 {
		event = args[0]
	}
	stdin, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	port, err := hookPort()
	if err == nil {
		err = events.HandleHook(event, stdin, port)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent hook:", err)
	}
	return 0
}

// runCodexNotify implements `cc-fleet-agent codex-notify`: Codex passes the
// notify JSON as argv[1]. Like hook, it always exits 0 and stays silent on
// failure.
func runCodexNotify(args []string) int {
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	port, err := hookPort()
	if err == nil {
		err = events.HandleCodexNotify(arg, port)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent codex-notify:", err)
	}
	return 0
}

// runHooks implements `cc-fleet-agent hooks install|uninstall|status
// [--claude] [--codex]` (both when neither flag is given). It writes the
// Claude settings.json hooks and the Codex config.toml notify, idempotently,
// preserving existing content, with a .bak backup.
func runHooks(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "用法: cc-fleet-agent hooks install|uninstall|status [--claude] [--codex] [--dir PROJECT_DIR]")
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("hooks", flag.ContinueOnError)
	doClaude := fs.Bool("claude", false, "只处理 Claude Code 的 hook")
	doCodex := fs.Bool("codex", false, "只处理 Codex 的 notify")
	dir := fs.String("dir", "", "把 Claude hook 装到该项目目录的 .claude/settings.json（项目级，\n只对在此目录启动的会话生效；留空=全局 ~/.claude/settings.json）。\nCodex 无项目级配置，始终写全局 ~/.codex/config.toml")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	claude, codex := *doClaude, *doCodex
	if !claude && !codex { // default: both
		claude, codex = true, true
	}

	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent hooks:", err)
		return 1
	}
	// Claude settings may be project-level (--dir) or global; Codex has no
	// project config, so its notify always goes to the global config.toml.
	claudePath := filepath.Join(home, ".claude", "settings.json")
	if *dir != "" {
		abs, err := filepath.Abs(*dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cc-fleet-agent hooks: --dir:", err)
			return 1
		}
		claudePath = filepath.Join(abs, ".claude", "settings.json")
	}
	codexPath := filepath.Join(home, ".codex", "config.toml")

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent hooks:", err)
		return 1
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}

	switch sub {
	case "install":
		rc := 0
		if claude {
			if err := events.InstallClaude(claudePath, exe); err != nil {
				fmt.Fprintln(os.Stderr, "Claude hook 安装失败:", err)
				rc = 1
			} else {
				fmt.Printf("已安装 Claude hook 到 %s\n", claudePath)
			}
		}
		if codex {
			if err := events.InstallCodex(codexPath, exe); err != nil {
				fmt.Fprintln(os.Stderr, "Codex notify 安装失败:", err)
				rc = 1
			} else {
				fmt.Printf("已安装 Codex notify 到 %s\n", codexPath)
			}
		}
		return rc
	case "uninstall":
		rc := 0
		if claude {
			if err := events.UninstallClaude(claudePath, exe); err != nil {
				fmt.Fprintln(os.Stderr, "Claude hook 卸载失败:", err)
				rc = 1
			} else {
				fmt.Printf("已从 %s 移除 Claude hook\n", claudePath)
			}
		}
		if codex {
			if err := events.UninstallCodex(codexPath, exe); err != nil {
				fmt.Fprintln(os.Stderr, "Codex notify 卸载失败:", err)
				rc = 1
			} else {
				fmt.Printf("已从 %s 移除 Codex notify\n", codexPath)
			}
		}
		return rc
	case "status":
		ci, _ := events.ClaudeInstalled(claudePath)
		xi, _ := events.CodexInstalled(codexPath)
		fmt.Printf("Claude hook (%s): %s\n", claudePath, installedText(ci))
		fmt.Printf("Codex notify (%s): %s\n", codexPath, installedText(xi))
		return 0
	default:
		fmt.Fprintln(os.Stderr, "未知子命令:", sub)
		fmt.Fprintln(os.Stderr, "用法: cc-fleet-agent hooks install|uninstall|status [--claude] [--codex] [--dir PROJECT_DIR]")
		return 2
	}
}

func installedText(ok bool) string {
	if ok {
		return "已安装"
	}
	return "未安装"
}
