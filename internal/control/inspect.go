package control

import (
	"context"
	"strings"

	"ccfleet/internal/discover"
)

// Read-only helpers the agent uses to correct the Attached flag it reports
// while recording. They never change a session; they only inspect it.

// TmuxNonControlAttached returns, per tmux session name, whether at least one
// non-control-mode client is attached. The recording client attaches in
// control mode (`tmux -C`), so excluding control-mode clients hides it (and
// any other control-mode client, e.g. an editor integration) from the Attached
// flag. The bool map omits sessions with no real client. ok is false when tmux
// has no server or the query failed, in which case the caller keeps the value
// discovery already reported.
func TmuxNonControlAttached(ctx context.Context) (attached map[string]bool, ok bool) {
	if !discover.Has("tmux") {
		return nil, false
	}
	out, err := run(ctx, "tmux", "list-clients", "-F", "#{client_session}\t#{client_flags}")
	if err != nil {
		return nil, false
	}
	m := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		name, flags, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		if !flagHas(flags, "control-mode") {
			m[name] = true
		}
	}
	return m, true
}

func flagHas(flags, want string) bool {
	for _, f := range strings.Split(flags, ",") {
		if strings.TrimSpace(f) == want {
			return true
		}
	}
	return false
}

// ScreenMulti returns, per screen session ID ("<pid>.<name>"), whether
// `screen -ls` reports it in multi-display mode ("Multi, ..."). A recording
// display attaches as one display: when a recorded session is not multi, the
// only display is ours, so the real session is detached. ok is false when the
// query failed.
func ScreenMulti(ctx context.Context) (multi map[string]bool, ok bool) {
	if !discover.Has("screen") {
		return nil, false
	}
	out, _ := run(ctx, "screen", "-ls") // exits non-zero when sessions exist
	m := map[string]bool{}
	for _, e := range discover.ParseScreenLS(out, nil) {
		m[e.ID()] = false
	}
	// Re-scan the raw lines for the "multi" marker, which ParseScreenLS drops.
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, " ") {
			continue
		}
		low := strings.ToLower(line)
		if !strings.Contains(low, "multi") {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		if _, known := m[id]; known {
			m[id] = true
		}
	}
	return m, true
}
