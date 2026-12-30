package events

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// marker identifies hook/notify entries this tool wrote, so install is
// idempotent and uninstall only removes our own (never other tools' hooks).
const marker = "cc-fleet-agent"

// claudeEvents lists the Claude Code hook events cc-fleet registers and whether
// the event takes a matcher. Stop and UserPromptSubmit do not take a matcher
// (docs/PROTOCOL.md §8); the rest get matcher "*".
var claudeEvents = []struct {
	Name    string
	Matcher bool
}{
	{"UserPromptSubmit", false},
	{"Notification", true},
	{"Stop", false},
	{"PermissionRequest", true},
	{"SessionStart", true},
	{"SessionEnd", true},
}

// claudeCommand is the hook command string for one event.
func claudeCommand(exe, event string) string { return exe + " hook " + event }

// isOurHookCommand reports whether a hook command string was written by us.
func isOurHookCommand(cmd string) bool {
	return strings.Contains(cmd, marker) && strings.Contains(cmd, " hook ")
}

// ---- Claude settings.json ----

// InstallClaude adds cc-fleet hooks to the Claude settings file at path,
// creating it (and parent dirs) when absent. It is idempotent (existing
// cc-fleet hooks are not duplicated) and preserves every other key and hook.
// exe is the absolute path to the agent binary. The previous file is backed up
// to path+".bak" before writing.
func InstallClaude(path, exe string) error {
	orig, settings, err := loadJSONObject(path)
	if err != nil {
		return err
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
		settings["hooks"] = hooks
	}
	for _, ev := range claudeEvents {
		arr := toSlice(hooks[ev.Name])
		if groupsHaveOurCommand(arr) {
			continue // already installed
		}
		entry := map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": claudeCommand(exe, ev.Name)}},
		}
		if ev.Matcher {
			entry["matcher"] = "*"
		}
		hooks[ev.Name] = append(arr, entry)
	}
	return writeJSONObject(path, settings, orig)
}

// UninstallClaude removes only the hooks cc-fleet wrote, preserving all others.
func UninstallClaude(path, exe string) error {
	orig, settings, err := loadJSONObject(path)
	if err != nil || orig == nil {
		return err // nothing to do when the file is absent
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		return nil
	}
	for _, ev := range claudeEvents {
		arr := toSlice(hooks[ev.Name])
		if arr == nil {
			continue
		}
		kept := filterOurGroups(arr)
		if len(kept) == 0 {
			delete(hooks, ev.Name)
		} else {
			hooks[ev.Name] = kept
		}
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	return writeJSONObject(path, settings, orig)
}

// ClaudeInstalled reports whether any cc-fleet hook is present in path.
func ClaudeInstalled(path string) (bool, error) {
	orig, settings, err := loadJSONObject(path)
	if err != nil || orig == nil {
		return false, err
	}
	hooks, _ := settings["hooks"].(map[string]any)
	for _, ev := range claudeEvents {
		if groupsHaveOurCommand(toSlice(hooks[ev.Name])) {
			return true, nil
		}
	}
	return false, nil
}

// groupsHaveOurCommand reports whether any matcher group in arr contains a
// hook command written by us.
func groupsHaveOurCommand(arr []any) bool {
	for _, g := range arr {
		for _, cmd := range groupCommands(g) {
			if isOurHookCommand(cmd) {
				return true
			}
		}
	}
	return false
}

// filterOurGroups drops hook entries we wrote; a group left with no hooks is
// dropped. Groups and entries we did not write are preserved unchanged.
func filterOurGroups(arr []any) []any {
	var kept []any
	for _, g := range arr {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		inner := toSlice(gm["hooks"])
		var keptInner []any
		for _, h := range inner {
			if hm, ok := h.(map[string]any); ok {
				if cmd, _ := hm["command"].(string); isOurHookCommand(cmd) {
					continue
				}
			}
			keptInner = append(keptInner, h)
		}
		if len(keptInner) == 0 {
			continue // whole group was ours
		}
		gm["hooks"] = keptInner
		kept = append(kept, gm)
	}
	return kept
}

// groupCommands returns the command strings of a matcher group's hook entries.
func groupCommands(g any) []string {
	gm, ok := g.(map[string]any)
	if !ok {
		return nil
	}
	var cmds []string
	for _, h := range toSlice(gm["hooks"]) {
		if hm, ok := h.(map[string]any); ok {
			if cmd, _ := hm["command"].(string); cmd != "" {
				cmds = append(cmds, cmd)
			}
		}
	}
	return cmds
}

func toSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// loadJSONObject reads path as a JSON object. A missing file yields a nil orig
// and an empty object. A present but non-object/invalid file is an error.
func loadJSONObject(path string) (orig []byte, obj map[string]any, err error) {
	orig, err = os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, map[string]any{}, nil
		}
		return nil, nil, err
	}
	if len(strings.TrimSpace(string(orig))) == 0 {
		return orig, map[string]any{}, nil
	}
	obj = map[string]any{}
	if err := json.Unmarshal(orig, &obj); err != nil {
		return orig, nil, fmt.Errorf("%s: %w", path, err)
	}
	return orig, obj, nil
}

// writeJSONObject backs up orig (when non-nil) to path+".bak", then writes the
// object indented with a trailing newline, creating parent dirs.
func writeJSONObject(path string, obj map[string]any, orig []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if orig != nil {
		if err := os.WriteFile(path+".bak", orig, 0o600); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

// ---- Codex config.toml ----

// codexNotifyLine is the top-level notify line cc-fleet writes.
func codexNotifyLine(exe string) string {
	return fmt.Sprintf("notify = [%q, %q]", exe, "codex-notify")
}

// isOurCodexNotify reports whether a top-level notify line is ours.
func isOurCodexNotify(line string) bool {
	return strings.Contains(line, marker) && strings.Contains(line, "codex-notify")
}

// InstallCodex adds a top-level `notify` to the Codex config at path when there
// is none, preserving every other line (including [projects.*], [tui], etc.).
// When a top-level notify already exists (ours or someone else's) it is left
// untouched. The previous file is backed up to path+".bak".
func InstallCodex(path, exe string) error {
	orig, lines, existed, err := loadLines(path)
	if err != nil {
		return err
	}
	if topLevelNotifyIndex(lines) >= 0 {
		return nil // a top-level notify already exists; do not clobber or duplicate
	}
	line := codexNotifyLine(exe)
	if at := firstTableHeaderIndex(lines); at >= 0 {
		lines = insertAt(lines, at, line)
	} else {
		lines = append(lines, line)
	}
	return writeLines(path, lines, orig, existed)
}

// UninstallCodex removes the top-level notify only when it is ours.
func UninstallCodex(path, exe string) error {
	orig, lines, existed, err := loadLines(path)
	if err != nil || !existed {
		return err
	}
	idx := topLevelNotifyIndex(lines)
	if idx < 0 || !isOurCodexNotify(lines[idx]) {
		return nil
	}
	lines = append(lines[:idx], lines[idx+1:]...)
	return writeLines(path, lines, orig, existed)
}

// CodexInstalled reports whether our top-level notify is present in path.
func CodexInstalled(path string) (bool, error) {
	_, lines, existed, err := loadLines(path)
	if err != nil || !existed {
		return false, err
	}
	idx := topLevelNotifyIndex(lines)
	return idx >= 0 && isOurCodexNotify(lines[idx]), nil
}

// topLevelNotifyIndex returns the index of a `notify =` line in the top-level
// section (before the first table header), or -1.
func topLevelNotifyIndex(lines []string) int {
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "[") { // reached the first table/array-of-tables
			return -1
		}
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if key := strings.TrimSpace(strings.SplitN(t, "=", 2)[0]); key == "notify" {
			return i
		}
	}
	return -1
}

// firstTableHeaderIndex returns the index of the first [table] or [[array]]
// header line, or -1 when there is none.
func firstTableHeaderIndex(lines []string) int {
	for i, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "[") {
			return i
		}
	}
	return -1
}

func insertAt(lines []string, at int, s string) []string {
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:at]...)
	out = append(out, s)
	return append(out, lines[at:]...)
}

// loadLines reads path split into lines. A missing file yields existed=false
// and an empty slice.
func loadLines(path string) (orig []byte, lines []string, existed bool, err error) {
	orig, err = os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	content := strings.TrimRight(string(orig), "\n")
	if content == "" {
		return orig, nil, true, nil
	}
	return orig, strings.Split(content, "\n"), true, nil
}

// writeLines backs up orig (when the file existed) to path+".bak", then writes
// the lines joined with newlines and a trailing newline.
func writeLines(path string, lines []string, orig []byte, existed bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if existed && orig != nil {
		if err := os.WriteFile(path+".bak", orig, 0o600); err != nil {
			return err
		}
	}
	out := strings.Join(lines, "\n") + "\n"
	return os.WriteFile(path, []byte(out), 0o600)
}
