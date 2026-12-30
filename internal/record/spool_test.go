package record

import (
	"fmt"
	"testing"

	"ccfleet/internal/proto"
)

func ev(session, data string) proto.RecEvent {
	return proto.RecEvent{Session: session, Dir: "o", T: 1, Data: []byte(data)}
}

func TestSpoolBatchCommitAbort(t *testing.T) {
	sp, err := OpenSpool(t.TempDir(), 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	for i := 0; i < 5; i++ {
		sp.Append(ev("tmux:a", fmt.Sprintf("line-%d", i)))
	}
	if sp.Len() != 5 {
		t.Fatalf("Len = %d, want 5", sp.Len())
	}

	// Batch then Abort must not consume anything.
	b := sp.Batch(1 << 20)
	if len(b) != 5 {
		t.Fatalf("Batch returned %d, want 5", len(b))
	}
	sp.Abort()
	if sp.Len() != 5 {
		t.Fatalf("Abort consumed events: Len = %d", sp.Len())
	}

	// Batch then Commit drops exactly the batched events, in order.
	b = sp.Batch(1 << 20)
	if string(b[0].Data) != "line-0" || string(b[4].Data) != "line-4" {
		t.Fatalf("out of order: %q..%q", b[0].Data, b[4].Data)
	}
	sp.Commit()
	if sp.Len() != 0 {
		t.Fatalf("Len after commit = %d, want 0", sp.Len())
	}
}

func TestSpoolBatchBytesLimit(t *testing.T) {
	sp, _ := OpenSpool(t.TempDir(), 0, t.Logf)
	defer sp.Close()
	for i := 0; i < 100; i++ {
		sp.Append(ev("s", "0123456789"))
	}
	b := sp.Batch(50) // a handful of events, not all 100
	if len(b) == 0 || len(b) >= 100 {
		t.Fatalf("Batch(50) returned %d events, want a small prefix", len(b))
	}
	sp.Commit()
	if sp.Len() != 100-len(b) {
		t.Fatalf("Len = %d after committing %d of 100", sp.Len(), len(b))
	}
}

func TestSpoolResumeAfterReopen(t *testing.T) {
	dir := t.TempDir()
	sp, _ := OpenSpool(dir, 0, t.Logf)
	for i := 0; i < 3; i++ {
		sp.Append(ev("s", fmt.Sprintf("x%d", i)))
	}
	// Simulate a send of the first event, then a crash before more are sent.
	b := sp.Batch(1 << 20)
	if len(b) != 3 {
		t.Fatalf("batch %d", len(b))
	}
	sp.Close() // no Commit: a crash mid-send

	sp2, err := OpenSpool(dir, 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer sp2.Close()
	if sp2.Len() != 3 {
		t.Fatalf("after reopen Len = %d, want 3 (nothing lost)", sp2.Len())
	}
	b = sp2.Batch(1 << 20)
	if len(b) != 3 || string(b[0].Data) != "x0" {
		t.Fatalf("resume batch wrong: %d %q", len(b), b[0].Data)
	}
}

func TestSpoolSizeCapDropsOldest(t *testing.T) {
	sp, _ := OpenSpool(t.TempDir(), 2000, t.Logf) // tiny cap
	defer sp.Close()
	for i := 0; i < 500; i++ {
		sp.Append(ev("s", fmt.Sprintf("event-number-%04d-padding-padding", i)))
	}
	if sp.Dropped() == 0 {
		t.Fatal("expected some events dropped over the cap")
	}
	// The newest events survive; the oldest were dropped.
	b := sp.Batch(1 << 20)
	if len(b) == 0 {
		t.Fatal("no events left")
	}
	last := string(b[len(b)-1].Data)
	if last != "event-number-0499-padding-padding" {
		t.Fatalf("newest event missing, last = %q", last)
	}
	t.Logf("dropped %d, kept %d", sp.Dropped(), len(b))
}
