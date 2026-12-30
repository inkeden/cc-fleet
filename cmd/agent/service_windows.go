//go:build windows

package main

// Windows service integration: run the cc-fleet agent under the Service Control
// Manager so it starts at boot and is restarted automatically (including after
// the agent self-updates and exits — see the self-replace note below).
//
//	cc-fleet-agent service install     register + start the service
//	cc-fleet-agent service uninstall   stop + remove the service
//	cc-fleet-agent service run         run as a service (invoked by the SCM);
//	                                   runs in the foreground if not a service
//
// Self-update coordination: a running .exe on Windows cannot be overwritten in
// place, so the auto-updater (internal/agent/update.go) must rename the live
// exe aside (e.g. cc-fleet-agent.exe -> cc-fleet-agent.exe.old) before writing
// the new one, then exit. The service is installed with "restart on any exit"
// recovery actions (SetRecoveryActionsOnNonCrashFailures(true)), so the SCM
// relaunches the new binary. The stale .old file can be deleted on next start.

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"ccfleet/internal/agent"
	"ccfleet/internal/discover"
	"ccfleet/internal/events"
)

const (
	serviceName    = "cc-fleet-agent"
	serviceDisplay = "cc-fleet agent"
	serviceDesc    = "cc-fleet 远程会话管理 agent"
)

func runService(args []string) int {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "run":
		return serviceRun()
	case "install":
		return serviceInstall()
	case "uninstall":
		return serviceUninstall()
	default:
		fmt.Fprintln(os.Stderr, "用法: cc-fleet-agent service install|uninstall|run")
		return 2
	}
}

// configDir holds agent.env and agent.log. install.ps1 puts the exe and
// agent.env together in %LOCALAPPDATA%\cc-fleet, so we use the running exe's own
// directory: a LocalSystem service then finds them regardless of whose
// %LOCALAPPDATA% the service account resolves to. Falls back to %LOCALAPPDATA%.
func configDir() string {
	if exe, err := os.Executable(); err == nil {
		if abs, aerr := filepath.Abs(exe); aerr == nil {
			exe = abs
		}
		return filepath.Dir(exe)
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, "AppData", "Local")
		}
	}
	return filepath.Join(base, "cc-fleet")
}

func agentEnvPath() string { return filepath.Join(configDir(), "agent.env") }

// loadEnvFile reads KEY=VALUE lines (optionally quoted) from path into the
// process environment. Missing file is not an error (flags/env may be set
// another way). Existing environment values are not overwritten.
func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k != "" {
			if _, set := os.LookupEnv(k); !set {
				os.Setenv(k, v)
			}
		}
	}
}

// newAgentFromEnv builds the agent from the environment (CCF_HUB/CCF_TOKEN and
// the optional CCF_EVENT_ADDR), after loading agent.env.
func newAgentFromEnv() (*agent.Agent, error) {
	loadEnvFile(agentEnvPath())
	return agent.New(agent.Config{
		HubURL:        os.Getenv("CCF_HUB"),
		Token:         os.Getenv("CCF_TOKEN"),
		Backend:       agent.PlatformBackend(discover.Options{}),
		RecordDir:     agent.DefaultRecordDir(),
		EventAddr:     eventAddr(),
		EventSpoolDir: agent.DefaultEventSpoolDir(),

		EventPortFiles: events.PortFiles(eventAddr()),
	})
}

// serviceRun runs the agent. Under the SCM it runs as a service; launched from
// a console it runs in the foreground (useful for debugging) until Ctrl+C.
func serviceRun() int {
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent service:", err)
		return 1
	}
	if !isSvc {
		return runForeground()
	}
	// As a service, stderr/stdout go nowhere useful; log to a file.
	if lf, err := os.OpenFile(filepath.Join(configDir(), "agent.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		log.SetOutput(lf)
	}
	if err := svc.Run(serviceName, &agentService{}); err != nil {
		log.Printf("cc-fleet-agent service 退出: %v", err)
		return 1
	}
	return 0
}

func runForeground() int {
	a, err := newAgentFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	log.Printf("cc-fleet-agent %s starting (foreground), hub %s", agent.Version, a.URL())
	if err := a.Run(ctx); err != nil && ctx.Err() == nil {
		log.Print(err)
		return 1
	}
	return 0
}

// agentService adapts the agent to the SCM Handler contract.
type agentService struct{}

func (agentService) Execute(_ []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	s <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() {
		a, err := newAgentFromEnv()
		if err != nil {
			runErr <- err
			return
		}
		runErr <- a.Run(ctx)
	}()

	s <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				s <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				cancel()
				s <- svc.Status{State: svc.StopPending}
				return false, 0
			default:
			}
		case err := <-runErr:
			// The agent stopped on its own (bad config, or it exited after a
			// self-update). Report an error exit so the SCM recovery action
			// restarts us on the new binary.
			if err != nil {
				log.Printf("cc-fleet-agent: %v", err)
			}
			s <- svc.Status{State: svc.StopPending}
			return false, 1
		}
	}
}

func serviceInstall() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-fleet-agent service install:", err)
		return 1
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	m, err := mgr.Connect()
	if err != nil {
		fmt.Fprintln(os.Stderr, "连接服务管理器失败（需要管理员权限）:", err)
		return 1
	}
	defer m.Disconnect()

	if s, err := m.OpenService(serviceName); err == nil {
		s.Close()
		fmt.Fprintf(os.Stderr, "服务 %s 已存在；请先运行 service uninstall\n", serviceName)
		return 1
	}

	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName:      serviceDisplay,
		Description:      serviceDesc,
		StartType:        mgr.StartAutomatic,
		ServiceType:      windows.SERVICE_WIN32_OWN_PROCESS,
		DelayedAutoStart: true,
	}, "service", "run")
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建服务失败:", err)
		return 1
	}
	defer s.Close()

	// Restart on any exit (including the clean exit the self-updater performs).
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 86400)
	_ = s.SetRecoveryActionsOnNonCrashFailures(true)

	if err := s.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "服务已创建但启动失败:", err)
		return 1
	}
	fmt.Printf("已安装并启动服务 %s\n", serviceName)
	return 0
}

func serviceUninstall() int {
	m, err := mgr.Connect()
	if err != nil {
		fmt.Fprintln(os.Stderr, "连接服务管理器失败（需要管理员权限）:", err)
		return 1
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "服务 %s 未安装\n", serviceName)
		return 1
	}
	defer s.Close()

	// Best-effort stop before delete.
	if _, err := s.Control(svc.Stop); err == nil {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if st, err := s.Query(); err == nil && st.State == svc.Stopped {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	if err := s.Delete(); err != nil {
		fmt.Fprintln(os.Stderr, "删除服务失败:", err)
		return 1
	}
	fmt.Printf("已卸载服务 %s\n", serviceName)
	return 0
}
