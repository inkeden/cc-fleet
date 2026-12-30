package sys

// Platform-neutral handler entry points. sys.info and proc.list delegate the
// platform-specific data collection to fillSysInfo / collectProcs (see the
// _linux and _darwin files); proc.kill is a thin wrapper over syscall.Kill.

import (
	"encoding/json"
	"errors"
	"os"
	"runtime"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

// handleSysInfo returns a one-shot system metrics snapshot.
func handleSysInfo(env rpcm4.Env, _ json.RawMessage) (any, error) {
	info := &proto.SysInfo{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		CPUCount: runtime.NumCPU(),
	}
	if h, err := os.Hostname(); err == nil {
		info.Hostname = h
	}
	// Platform collectors are best-effort: they fill what they can and leave
	// the rest zero rather than failing the whole call.
	fillSysInfo(env.Context(), info)
	return info, nil
}

// handleProcList returns the process table.
func handleProcList(env rpcm4.Env, _ json.RawMessage) (any, error) {
	procs, err := collectProcs(env.Context())
	if err != nil {
		return nil, err
	}
	return &proto.ProcList{Procs: procs}, nil
}

// handleProcKill sends a signal to a process. It refuses pid <= 1 so init (and
// obviously-bogus pids) can never be targeted. Signal delivery is
// platform-specific (POSIX signals on Unix, process termination on Windows);
// see signalProcess in kill_unix.go / kill_windows.go.
func handleProcKill(_ rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.ProcKillParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.PID <= 1 {
		return nil, errors.New("refusing to signal pid <= 1")
	}
	if err := signalProcess(p.PID, p.Signal); err != nil {
		return nil, err
	}
	return empty{}, nil
}
