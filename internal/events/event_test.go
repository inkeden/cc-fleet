package events

import (
	"testing"

	"ccfleet/internal/proto"
)

func TestBuildClaudeEvent(t *testing.T) {
	const sid = "code-abc"
	cases := []struct {
		name    string
		event   string
		in      ClaudeHookInput
		wantTyp string
		wantSt  string
		check   func(t *testing.T, ev proto.SessionEvent)
	}{
		{
			name:    "prompt",
			event:   "UserPromptSubmit",
			in:      ClaudeHookInput{SessionID: sid, Prompt: "hello there"},
			wantTyp: proto.EventPrompt,
			wantSt:  proto.StatusRunning,
			check:   func(t *testing.T, ev proto.SessionEvent) { eq(t, ev.Message, "hello there") },
		},
		{
			name:    "notification permission",
			event:   "Notification",
			in:      ClaudeHookInput{SessionID: sid, NotificationType: "permission_prompt", Title: "ti", Message: "msg"},
			wantTyp: proto.EventNotification,
			wantSt:  proto.StatusWaitingApproval,
			check: func(t *testing.T, ev proto.SessionEvent) {
				eq(t, ev.Notif, "permission_prompt")
				eq(t, ev.Title, "ti")
				eq(t, ev.Message, "msg")
			},
		},
		{
			name:    "notification idle",
			event:   "Notification",
			in:      ClaudeHookInput{SessionID: sid, NotificationType: "idle_prompt"},
			wantTyp: proto.EventNotification,
			wantSt:  proto.StatusWaitingInput,
		},
		{
			name:    "stop",
			event:   "Stop",
			in:      ClaudeHookInput{SessionID: sid, LastAssistantMessage: "done"},
			wantTyp: proto.EventStop,
			wantSt:  proto.StatusWaitingInput,
			check:   func(t *testing.T, ev proto.SessionEvent) { eq(t, ev.Message, "done") },
		},
		{
			name:    "permission request with bash command",
			event:   "PermissionRequest",
			in:      ClaudeHookInput{SessionID: sid, ToolName: "Bash", ToolInput: []byte(`{"command":"rm -rf /tmp/x"}`)},
			wantTyp: proto.EventPermission,
			wantSt:  proto.StatusWaitingApproval,
			check: func(t *testing.T, ev proto.SessionEvent) {
				eq(t, ev.Tool, "Bash")
				eq(t, ev.Command, "rm -rf /tmp/x")
			},
		},
		{
			name:    "session start",
			event:   "SessionStart",
			in:      ClaudeHookInput{SessionID: sid, Source: "resume"},
			wantTyp: proto.EventSessionStart,
			wantSt:  proto.StatusRunning,
			check:   func(t *testing.T, ev proto.SessionEvent) { eq(t, ev.Source, "resume") },
		},
		{
			name:    "session end",
			event:   "SessionEnd",
			in:      ClaudeHookInput{SessionID: sid, Reason: "logout"},
			wantTyp: proto.EventSessionEnd,
			wantSt:  proto.StatusEnded,
			check:   func(t *testing.T, ev proto.SessionEvent) { eq(t, ev.Reason, "logout") },
		},
		{
			name:    "fallback to hook_event_name",
			event:   "",
			in:      ClaudeHookInput{SessionID: sid, HookEventName: "Stop"},
			wantTyp: proto.EventStop,
			wantSt:  proto.StatusWaitingInput,
		},
		{
			name:    "unknown hook => empty type",
			event:   "PreToolUse",
			in:      ClaudeHookInput{SessionID: sid},
			wantTyp: "",
			wantSt:  "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := BuildClaudeEvent(c.event, &c.in, "tmux:x", 1_700_000_000_000)
			eq(t, ev.Type, c.wantTyp)
			eq(t, ev.Status, c.wantSt)
			if c.wantTyp != "" {
				eq(t, ev.Agent, "claude")
				eq(t, ev.Session, "tmux:x")
				eq(t, ev.CodeSID, sid)
				if ev.T != 1_700_000_000_000 {
					t.Errorf("T = %d", ev.T)
				}
			}
			if c.check != nil {
				c.check(t, ev)
			}
		})
	}
}

func TestBuildClaudeEventTruncates(t *testing.T) {
	long := make([]byte, 0, 1000)
	for i := 0; i < 1000; i++ {
		long = append(long, 'a')
	}
	ev := BuildClaudeEvent("Stop", &ClaudeHookInput{LastAssistantMessage: string(long)}, "", 1)
	if len([]rune(ev.Message)) != maxMessage {
		t.Fatalf("message not truncated to %d: %d", maxMessage, len([]rune(ev.Message)))
	}
}

func TestBuildCodexEvent(t *testing.T) {
	ev, ok := BuildCodexEvent(&CodexNotify{Type: "agent-turn-complete", ThreadID: "th1", LastAssistantMessage: "reply"}, "tmux:y", 42)
	if !ok {
		t.Fatal("agent-turn-complete not handled")
	}
	eq(t, ev.Type, proto.EventTurnComplete)
	eq(t, ev.Status, proto.StatusWaitingInput)
	eq(t, ev.Agent, "codex")
	eq(t, ev.CodeSID, "th1")
	eq(t, ev.Message, "reply")
	eq(t, ev.Session, "tmux:y")

	if _, ok := BuildCodexEvent(&CodexNotify{Type: "other"}, "", 0); ok {
		t.Fatal("non-turn-complete should be ignored")
	}
}

func TestResolveSession(t *testing.T) {
	// tmux via TMUX_PANE -> queried session name.
	env := func(m map[string]string) Env { return func(k string) string { return m[k] } }
	got := ResolveSession(env(map[string]string{"TMUX_PANE": "%3"}), func(pane string) (string, error) {
		eq(t, pane, "%3")
		return "work\n", nil
	})
	eq(t, got, "tmux:work")

	// screen via STY.
	got = ResolveSession(env(map[string]string{"STY": "12345.main"}), nil)
	eq(t, got, "screen:12345.main")

	// tmux query failure falls through to screen.
	got = ResolveSession(env(map[string]string{"TMUX_PANE": "%1", "STY": "9.s"}),
		func(string) (string, error) { return "", errFail })
	eq(t, got, "screen:9.s")

	// neither -> "".
	eq(t, ResolveSession(env(nil), nil), "")
}

var errFail = &stubErr{}

type stubErr struct{}

func (*stubErr) Error() string { return "fail" }

func eq(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
