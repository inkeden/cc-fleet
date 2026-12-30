// Package sys implements the agent-side M4 system observation and control
// handlers (sys.info, proc.list, proc.kill, svc.list, svc.action). It reads
// /proc on Linux with pure Go and shells out to ps/systemctl/launchctl where
// /proc is unavailable (darwin) or for service management. Handlers register
// with rpcm4 so the agent can dispatch them without importing this package
// directly.
//
// All external commands run under env.Context() with a per-call timeout so a
// hung tool cannot wedge the RPC. No third-party dependencies are used.
package sys

import (
	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

func init() {
	rpcm4.Register(proto.MethodSysInfo, handleSysInfo)
	rpcm4.Register(proto.MethodProcList, handleProcList)
	rpcm4.Register(proto.MethodProcKill, handleProcKill)
	rpcm4.Register(proto.MethodSvcList, handleSvcList)
	rpcm4.Register(proto.MethodSvcAction, handleSvcAction)
}

// empty is the {} result returned by handlers whose protocol result is empty.
type empty struct{}
