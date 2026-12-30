package sys

// Helpers for running external commands under the RPC context with a bounded
// timeout, used by svc.* on all platforms and by the darwin collectors.

import (
	"bytes"
	"context"
	"os/exec"
	"time"
)

// defaultCmdTimeout bounds any single external command.
const defaultCmdTimeout = 8 * time.Second

// runCmd executes name with args under a child of ctx limited to timeout and
// returns captured stdout and stderr (trimmed is left to callers).
func runCmd(ctx context.Context, timeout time.Duration, name string, args ...string) (stdout, stderr string, err error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}
