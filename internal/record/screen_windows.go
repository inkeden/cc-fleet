//go:build windows

package record

import (
	"context"

	"ccfleet/internal/proto"
)

// Windows has no GNU screen, so there is never a KindScreen session to record
// (discover reports no "screen" kind on Windows). This no-op starter exists so
// the record package compiles on Windows; Recorder.Update never invokes it
// there. Windows session output is recorded via the direct-recording path
// (DirectWriter), which the ConPTY session backend feeds.
func recordScreen(_ context.Context, _ proto.Session, _ func(proto.RecEvent), _ logf) {}
