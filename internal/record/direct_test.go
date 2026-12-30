package record

import (
	"os"
	"strings"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// TestDirectRoundTrip writes events with a DirectWriter (as the `rec` proxy
// does) and checks the Recorder's background ingest moves them into the spool.
func TestDirectRoundTrip(t *testing.T) {
	dir := t.TempDir()
	r, err := New(dir, 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	w, err := OpenDirectWriter(dir, "tmux:ccf-test-direct")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(proto.RecEvent{Session: "tmux:ccf-test-direct", Dir: "o", Data: []byte("中文录制\n")}); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(proto.RecEvent{Session: "tmux:ccf-test-direct", Dir: "i", Data: []byte("ls\r")}); err != nil {
		t.Fatal(err)
	}

	// The background ingest scans once a second.
	deadline := time.Now().Add(5 * time.Second)
	for r.spool.Len() < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	b := r.spool.Batch(1 << 20)
	if len(b) < 2 {
		t.Fatalf("ingested %d events, want 2", len(b))
	}
	var out, in string
	for _, e := range b {
		switch e.Dir {
		case "o":
			out += string(e.Data)
		case "i":
			in += string(e.Data)
		}
	}
	if !strings.Contains(out, "中文录制") {
		t.Fatalf("output not recorded: %q", out)
	}
	if !strings.Contains(in, "ls") {
		t.Fatalf("input not recorded: %q", in)
	}

	// Closing the writer marks the file complete; the ingest then removes it.
	_ = w.Close()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if entries, _ := os.ReadDir(r.directDir); len(entries) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("closed direct file was not removed after ingest")
}
