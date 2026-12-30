package events

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The exe path's base must be "cc-fleet-agent" so the install marker matches.
const testExe = "/opt/cc-fleet/cc-fleet-agent"

// cclogSettings is a Claude settings.json that already has cclog's
// SessionStart/SessionEnd hooks and other keys; install must preserve all of it.
const cclogSettings = `{
  "model": "opus",
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          { "type": "command", "command": "/usr/bin/python3 /data/claude-code-logger/session_start.py claude", "timeout": 30 }
        ]
      }
    ],
    "SessionEnd": [
      {
        "hooks": [
          { "type": "command", "command": "/usr/bin/python3 /data/claude-code-logger/session_end.py claude", "timeout": 10 }
        ]
      }
    ]
  },
  "theme": "dark"
}`

func TestInstallClaudeIdempotentPreservesCclog(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude", "settings.json")
	mustWrite(t, path, cclogSettings)

	// Install twice: must be idempotent.
	for i := 0; i < 2; i++ {
		if err := InstallClaude(path, testExe); err != nil {
			t.Fatalf("install #%d: %v", i, err)
		}
	}

	obj := readJSON(t, path)
	hooks := obj["hooks"].(map[string]any)

	// cclog hooks preserved and other keys intact.
	if obj["model"] != "opus" || obj["theme"] != "dark" {
		t.Fatalf("top-level keys lost: %v", obj)
	}
	assertCommandCount(t, hooks, "SessionStart", "session_start.py", 1)
	assertCommandCount(t, hooks, "SessionEnd", "session_end.py", 1)

	// Each cc-fleet event present exactly once.
	for _, ev := range claudeEvents {
		assertCommandCount(t, hooks, ev.Name, claudeCommand(testExe, ev.Name), 1)
	}
	// Stop/UserPromptSubmit must not carry a matcher; the matcher ones must.
	assertMatcher(t, hooks, "Stop", testExe, false)
	assertMatcher(t, hooks, "UserPromptSubmit", testExe, false)
	assertMatcher(t, hooks, "Notification", testExe, true)
	assertMatcher(t, hooks, "SessionStart", testExe, true)

	// A backup was written.
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("no backup: %v", err)
	}

	if ok, _ := ClaudeInstalled(path); !ok {
		t.Fatal("ClaudeInstalled false after install")
	}

	// Uninstall leaves only cclog.
	if err := UninstallClaude(path, testExe); err != nil {
		t.Fatal(err)
	}
	obj = readJSON(t, path)
	hooks = obj["hooks"].(map[string]any)
	assertCommandCount(t, hooks, "SessionStart", "session_start.py", 1)
	assertCommandCount(t, hooks, "SessionEnd", "session_end.py", 1)
	for _, ev := range claudeEvents {
		assertCommandCount(t, hooks, ev.Name, claudeCommand(testExe, ev.Name), 0)
	}
	// cc-fleet-only events (UserPromptSubmit etc.) were removed entirely.
	if _, ok := hooks["UserPromptSubmit"]; ok {
		t.Fatal("empty UserPromptSubmit key not removed")
	}
	if ok, _ := ClaudeInstalled(path); ok {
		t.Fatal("ClaudeInstalled true after uninstall")
	}
}

func TestInstallClaudeCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "settings.json")
	if err := InstallClaude(path, testExe); err != nil {
		t.Fatal(err)
	}
	obj := readJSON(t, path) // must be valid JSON
	if _, ok := obj["hooks"].(map[string]any); !ok {
		t.Fatal("no hooks created")
	}
}

const codexConfig = `model = "gpt-6"
model_reasoning_effort = "xhigh"

[projects."/home/alice"]
trust_level = "trusted"

[tui]
theme = "dark"
`

func TestInstallCodexIdempotentPreservesTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".codex", "config.toml")
	mustWrite(t, path, codexConfig)

	for i := 0; i < 2; i++ {
		if err := InstallCodex(path, testExe); err != nil {
			t.Fatalf("install #%d: %v", i, err)
		}
	}
	content := readFile(t, path)

	// Our notify present exactly once, at top level (before the first table).
	if n := strings.Count(content, "codex-notify"); n != 1 {
		t.Fatalf("notify count = %d:\n%s", n, content)
	}
	notifyIdx := strings.Index(content, "notify =")
	tableIdx := strings.Index(content, "[projects")
	if notifyIdx < 0 || tableIdx < 0 || notifyIdx > tableIdx {
		t.Fatalf("notify not top-level:\n%s", content)
	}
	// Existing tables preserved.
	for _, want := range []string{`[projects."/home/alice"]`, `trust_level = "trusted"`, "[tui]", `theme = "dark"`, `model = "gpt-6"`} {
		if !strings.Contains(content, want) {
			t.Fatalf("lost %q:\n%s", want, content)
		}
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("no backup: %v", err)
	}
	if ok, _ := CodexInstalled(path); !ok {
		t.Fatal("CodexInstalled false after install")
	}

	// Uninstall removes only our notify.
	if err := UninstallCodex(path, testExe); err != nil {
		t.Fatal(err)
	}
	content = readFile(t, path)
	if strings.Contains(content, "codex-notify") {
		t.Fatalf("notify not removed:\n%s", content)
	}
	for _, want := range []string{`[projects."/home/alice"]`, "[tui]", `model = "gpt-6"`} {
		if !strings.Contains(content, want) {
			t.Fatalf("uninstall lost %q:\n%s", want, content)
		}
	}
	if ok, _ := CodexInstalled(path); ok {
		t.Fatal("CodexInstalled true after uninstall")
	}
}

func TestInstallCodexKeepsExistingNotify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	mustWrite(t, path, "notify = [\"/usr/bin/other\", \"hook\"]\n[tui]\ntheme = \"x\"\n")
	if err := InstallCodex(path, testExe); err != nil {
		t.Fatal(err)
	}
	content := readFile(t, path)
	if strings.Contains(content, "codex-notify") {
		t.Fatalf("clobbered someone else's notify:\n%s", content)
	}
	if !strings.Contains(content, "/usr/bin/other") {
		t.Fatalf("lost existing notify:\n%s", content)
	}
	// Our uninstall must not touch a notify that is not ours.
	if err := UninstallCodex(path, testExe); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, path), "/usr/bin/other") {
		t.Fatal("uninstall removed a foreign notify")
	}
}

func TestInstallCodexCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x", "config.toml")
	if err := InstallCodex(path, testExe); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, path), "codex-notify") {
		t.Fatal("notify not written to new file")
	}
}

// ---- helpers ----

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	obj := map[string]any{}
	if err := json.Unmarshal([]byte(readFile(t, path)), &obj); err != nil {
		t.Fatalf("invalid JSON at %s: %v", path, err)
	}
	return obj
}

// assertCommandCount asserts how many hook entries of event contain sub.
func assertCommandCount(t *testing.T, hooks map[string]any, event, sub string, want int) {
	t.Helper()
	got := 0
	for _, g := range toSlice(hooks[event]) {
		for _, cmd := range groupCommands(g) {
			if strings.Contains(cmd, sub) {
				got++
			}
		}
	}
	if got != want {
		t.Errorf("event %s: %q count = %d, want %d", event, sub, got, want)
	}
}

// assertMatcher asserts our group for event has (or lacks) a matcher key.
func assertMatcher(t *testing.T, hooks map[string]any, event, exe string, wantMatcher bool) {
	t.Helper()
	for _, g := range toSlice(hooks[event]) {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		for _, cmd := range groupCommands(g) {
			if cmd != claudeCommand(exe, event) {
				continue
			}
			_, has := gm["matcher"]
			if has != wantMatcher {
				t.Errorf("event %s matcher present=%v, want %v", event, has, wantMatcher)
			}
			return
		}
	}
	t.Errorf("event %s: our command group not found", event)
}
