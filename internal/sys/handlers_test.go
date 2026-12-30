package sys

import (
	"encoding/json"
	"os/exec"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// TestProcKillOwnChild only ever signals a child process this test started
// (`sleep 30`), never an arbitrary pid, so it is safe on a shared machine.
func TestProcKillOwnChild(t *testing.T) {
	for _, sig := range []string{"TERM", "KILL"} {
		t.Run(sig, func(t *testing.T) {
			cmd := exec.Command("sleep", "30")
			if err := cmd.Start(); err != nil {
				t.Fatalf("start sleep: %v", err)
			}
			pid := cmd.Process.Pid
			// Ensure cleanup even if the handler fails to kill it.
			defer func() { _ = cmd.Process.Kill() }()

			params, _ := json.Marshal(proto.ProcKillParams{PID: pid, Signal: sig})
			if _, err := handleProcKill(newTestEnv(), params); err != nil {
				t.Fatalf("handleProcKill: %v", err)
			}

			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
				// Process exited (killed by our signal) — success.
			case <-time.After(5 * time.Second):
				t.Fatal("child did not exit after signal")
			}
		})
	}
}

func TestProcKillRejectsInit(t *testing.T) {
	for _, pid := range []int{0, 1, -5} {
		params, _ := json.Marshal(proto.ProcKillParams{PID: pid, Signal: "TERM"})
		if _, err := handleProcKill(newTestEnv(), params); err == nil {
			t.Errorf("pid %d: expected refusal, got nil error", pid)
		}
	}
}

func TestProcKillBadSignal(t *testing.T) {
	params, _ := json.Marshal(proto.ProcKillParams{PID: 999999, Signal: "NOPE"})
	if _, err := handleProcKill(newTestEnv(), params); err == nil {
		t.Error("expected error for unknown signal")
	}
}

// TestSvcActionValidation checks the action is validated before any command
// runs, so the test never touches a real service.
func TestSvcActionValidation(t *testing.T) {
	// Invalid action -> error, no exec.
	bad, _ := json.Marshal(proto.SvcActionParams{Name: "x.service", Action: "frobnicate"})
	if _, err := handleSvcAction(newTestEnv(), bad); err == nil {
		t.Error("expected error for invalid action")
	}
	// Missing name -> error.
	noName, _ := json.Marshal(proto.SvcActionParams{Action: "start"})
	if _, err := handleSvcAction(newTestEnv(), noName); err == nil {
		t.Error("expected error for missing name")
	}
}

// TestSvcListNoError checks svc.list returns a well-formed result without
// erroring. It is read-only.
func TestSvcListNoError(t *testing.T) {
	params, _ := json.Marshal(proto.SvcListParams{Scope: "user"})
	out, err := handleSvcList(newTestEnv(), params)
	if err != nil {
		t.Fatalf("handleSvcList: %v", err)
	}
	sl, ok := out.(*proto.SvcList)
	if !ok {
		t.Fatalf("result type %T", out)
	}
	if sl.Scope != "user" {
		t.Errorf("scope = %q", sl.Scope)
	}
	if sl.Manager == "" {
		t.Error("manager empty")
	}
}
