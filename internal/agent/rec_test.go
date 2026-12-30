package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccfleet/internal/proto"
)

// TestRunRec checks the `rec` PTY proxy records both the wrapped command's
// output (dir "o") and the input it is fed (dir "i") into the local spool.
func TestRunRec(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a subprocess")
	}
	spool := t.TempDir()
	var out bytes.Buffer
	in := strings.NewReader("INPUT中文\r")
	code, err := RunRec(context.Background(), RecConfig{
		SpoolDir: spool,
		Session:  "tmux:ccf-test-rec",
		Argv:     []string{"sh", "-c", "printf 'OUT中文录制\\n'"},
		Stdin:    in,
		Stdout:   &out,
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatalf("RunRec: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	if !strings.Contains(out.String(), "OUT中文录制") {
		t.Fatalf("proxy did not forward output: %q", out.String())
	}

	o, i := readDirectEvents(t, filepath.Join(spool, "direct"))
	if !strings.Contains(o, "OUT中文录制") {
		t.Fatalf("output not recorded: %q", o)
	}
	if !strings.Contains(i, "INPUT中文") {
		t.Fatalf("input not recorded: %q", i)
	}
}

// readDirectEvents concatenates the "o" and "i" data of every event in the
// direct-recording files under dir.
func readDirectEvents(t *testing.T, dir string) (out, in string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read direct dir: %v", err)
	}
	var ob, ib strings.Builder
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, ln := range bytes.Split(data, []byte{'\n'}) {
			if len(ln) == 0 {
				continue
			}
			var ev proto.RecEvent
			if json.Unmarshal(ln, &ev) != nil {
				continue
			}
			switch ev.Dir {
			case "o":
				ob.Write(ev.Data)
			case "i":
				ib.Write(ev.Data)
			}
		}
	}
	return ob.String(), ib.String()
}
