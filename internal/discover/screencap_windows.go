//go:build windows

package discover

import (
	"context"
	"errors"
)

// Windows has no GNU screen, so screen capture is never reached here (Kinds()
// reports no "screen" kind and ScreenSessions returns nil). This stub exists so
// the discover package compiles on Windows; it matches the Unix signature.

// ErrCaptureUnsafe mirrors the Unix sentinel so callers can compare against it
// on any platform.
var ErrCaptureUnsafe = errors.New("screen capture skipped: attaching could disturb this session")

// ScreenCapture is unavailable on Windows (no GNU screen).
func ScreenCapture(_ context.Context, _ ScreenEntry, _ *ProcTable) (string, error) {
	return "", errors.New("screen capture is not supported on Windows")
}
