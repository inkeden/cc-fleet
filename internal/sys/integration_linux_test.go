//go:build linux

package sys

import (
	"os"
	"testing"

	"ccfleet/internal/proto"
)

// TestSysInfoReal runs sys.info against the live /proc and asserts the basic
// invariants. It is entirely read-only.
func TestSysInfoReal(t *testing.T) {
	out, err := handleSysInfo(newTestEnv(), nil)
	if err != nil {
		t.Fatalf("handleSysInfo: %v", err)
	}
	info := out.(*proto.SysInfo)
	if info.MemTotal == 0 {
		t.Error("MemTotal should be > 0")
	}
	if info.CPUCount == 0 {
		t.Error("CPUCount should be > 0")
	}
	if len(info.Disks) == 0 {
		t.Error("expected at least one disk")
	}
	if info.Uptime == 0 {
		t.Error("Uptime should be > 0")
	}
	if info.OS != "linux" {
		t.Errorf("OS = %q", info.OS)
	}
}

// TestProcListReal runs proc.list and asserts the test process's own pid is in
// the table. Read-only.
func TestProcListReal(t *testing.T) {
	out, err := handleProcList(newTestEnv(), nil)
	if err != nil {
		t.Fatalf("handleProcList: %v", err)
	}
	procs := out.(*proto.ProcList).Procs
	if len(procs) == 0 {
		t.Fatal("empty process list")
	}
	self := os.Getpid()
	var found *proto.ProcInfo
	for i := range procs {
		if procs[i].PID == self {
			found = &procs[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("own pid %d not found in process list", self)
	}
	if found.Command == "" {
		t.Error("own process has empty command")
	}
	if found.PPID == 0 {
		t.Error("own process has zero ppid")
	}
}
