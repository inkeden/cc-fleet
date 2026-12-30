// Package events turns Claude Code hook calls and Codex notify calls on the
// machine into cc-fleet SessionEvents, keeps a per-session status table the
// agent stamps onto discovered sessions, serves a loopback HTTP port the hook
// subcommands POST to, and installs/uninstalls the hook/notify wiring.
//
// It only depends on internal/proto and internal/discover; the agent wires it
// into the hub connection (see internal/agent).
package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// DefaultEventAddr is the loopback address the agent's event port binds: a
// free port, which the hook/codex-notify subcommands find through the port
// file (see portfile.go). --event-addr / CCF_EVENT_ADDR pin it.
const DefaultEventAddr = "127.0.0.1:0"

// Preview/field length caps (match docs/PROTOCOL.md & proto.SessionEvent).
const (
	maxMessage = 500
	maxCommand = 300
	maxPreview = 200
)

// Env looks up an environment variable; injectable for tests.
type Env func(key string) string

// osEnv reads the real process environment.
func osEnv(k string) string { return os.Getenv(k) }

// ClaudeHookInput is the union of the fields Claude Code writes to a hook's
// stdin as JSON. Only the fields relevant to the event are set per call.
type ClaudeHookInput struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	PermissionMode string `json:"permission_mode"`

	// Notification
	Message          string `json:"message"`
	Title            string `json:"title"`
	NotificationType string `json:"notification_type"` // permission_prompt | idle_prompt

	// PermissionRequest
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"` // Bash: {"command": "..."}
	McpServer string          `json:"mcp_server"`

	// Stop
	LastAssistantMessage string `json:"last_assistant_message"`
	StopHookActive       bool   `json:"stop_hook_active"`

	// SessionStart
	Source string `json:"source"` // startup | resume | clear | compact | fork

	// SessionEnd
	Reason string `json:"reason"` // clear | resume | logout | prompt_input_exit | other

	// UserPromptSubmit
	Prompt string `json:"prompt"`
}

// CodexNotify is the JSON Codex passes as argv[1] to its notify program.
type CodexNotify struct {
	Type                 string   `json:"type"`      // currently only "agent-turn-complete"
	ThreadID             string   `json:"thread-id"` // Codex session id (for resume)
	TurnID               string   `json:"turn-id"`
	Cwd                  string   `json:"cwd"`
	InputMessages        []string `json:"input-messages"`
	LastAssistantMessage string   `json:"last-assistant-message"`
}

// BuildClaudeEvent maps a Claude hook invocation to a SessionEvent. event is the
// hook name (the `hook <event>` arg); it falls back to in.HookEventName. session
// is the resolved fleet session id ("" if unknown). nowMs is the event time. The
// returned event has an empty Type for an unrecognised hook name.
func BuildClaudeEvent(event string, in *ClaudeHookInput, session string, nowMs int64) proto.SessionEvent {
	if event == "" {
		event = in.HookEventName
	}
	ev := proto.SessionEvent{
		Session: session,
		Agent:   "claude",
		CodeSID: in.SessionID,
		T:       nowMs,
	}
	switch event {
	case "UserPromptSubmit":
		ev.Type = proto.EventPrompt
		ev.Status = proto.StatusRunning
		ev.Message = discover.Truncate(in.Prompt, maxMessage)
	case "Notification":
		ev.Type = proto.EventNotification
		ev.Notif = in.NotificationType
		ev.Title = in.Title
		ev.Message = discover.Truncate(in.Message, maxMessage)
		switch in.NotificationType {
		case "permission_prompt":
			ev.Status = proto.StatusWaitingApproval
		case "idle_prompt":
			ev.Status = proto.StatusWaitingInput
		}
	case "Stop":
		ev.Type = proto.EventStop
		ev.Status = proto.StatusWaitingInput
		ev.Message = discover.Truncate(in.LastAssistantMessage, maxMessage)
	case "PermissionRequest":
		ev.Type = proto.EventPermission
		ev.Status = proto.StatusWaitingApproval
		ev.Tool = in.ToolName
		ev.Command = discover.Truncate(bashCommand(in.ToolInput), maxCommand)
	case "SessionStart":
		ev.Type = proto.EventSessionStart
		ev.Source = in.Source
		// Keep the source visible on the events page (Message is the persisted,
		// returned field; Source is only carried for the live status table).
		if in.Source != "" {
			ev.Message = "来源：" + in.Source
		}
		// A start/resume means the CLI is live again; treat it as active until
		// the next Stop/Notification refines it. This also clears a prior
		// "ended" for a reused fleet session id.
		ev.Status = proto.StatusRunning
	case "SessionEnd":
		ev.Type = proto.EventSessionEnd
		ev.Reason = in.Reason
		if in.Reason != "" {
			ev.Message = "原因：" + in.Reason
		}
		ev.Status = proto.StatusEnded
	default:
		// Unknown hook: leave Type empty; caller ignores it.
	}
	return ev
}

// bashCommand extracts tool_input.command (Claude puts a Bash command there).
func bashCommand(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var ti struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(raw, &ti)
	return ti.Command
}

// BuildCodexEvent maps a Codex notify payload to a SessionEvent. ok is false for
// notify types cc-fleet does not map (only agent-turn-complete is handled).
func BuildCodexEvent(in *CodexNotify, session string, nowMs int64) (proto.SessionEvent, bool) {
	if in.Type != "agent-turn-complete" {
		return proto.SessionEvent{}, false
	}
	return proto.SessionEvent{
		Session: session,
		Agent:   "codex",
		Type:    proto.EventTurnComplete,
		Status:  proto.StatusWaitingInput,
		Message: discover.Truncate(in.LastAssistantMessage, maxMessage),
		CodeSID: in.ThreadID,
		T:       nowMs,
	}, true
}

// ResolveSession determines the fleet session id from the hook's inherited
// environment: tmux via $TMUX_PANE (asking tmux for the session name), else
// screen via $STY ("<pid>.<name>"). It returns "" when neither is available, so
// the hub/agent can fall back to cwd matching. tmuxName runs the (read-only)
// tmux query; it is injectable for tests.
func ResolveSession(env Env, tmuxName func(pane string) (string, error)) string {
	if pane := strings.TrimSpace(env("TMUX_PANE")); pane != "" && tmuxName != nil {
		if name, err := tmuxName(pane); err == nil {
			if name = strings.TrimSpace(name); name != "" {
				return proto.KindTmux + ":" + name
			}
		}
	}
	if sty := strings.TrimSpace(env("STY")); sty != "" {
		return proto.KindScreen + ":" + sty
	}
	return ""
}

// tmuxSessionName asks the running tmux server for the session a pane belongs
// to. It keeps the inherited environment ($TMUX points at the socket of the
// server the hook runs under) and never changes anything (display-message).
func tmuxSessionName(pane string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "display-message", "-p", "-t", pane, "#{session_name}").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// PostEvent POSTs a SessionEvent to the agent's loopback event port. It uses a
// short timeout (the port is local) and reports errors to the caller, which
// stays silent so a hook never slows Claude down.
func PostEvent(addr, secret string, ev *proto.SessionEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/event", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(secretHeader, secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("event port: HTTP %d", resp.StatusCode)
	}
	return nil
}

// HandleHook is the body of `cc-fleet-agent hook <event>`: it parses stdin,
// resolves the session from the environment, builds the event and POSTs it. It
// never writes to stdout (Claude would inject it as context); errors are
// returned for the caller to log to stderr only.
func HandleHook(event string, stdin []byte, port Port) error {
	var in ClaudeHookInput
	if len(bytes.TrimSpace(stdin)) > 0 {
		_ = json.Unmarshal(stdin, &in) // tolerate malformed input
	}
	session := ResolveSession(osEnv, tmuxSessionName)
	ev := BuildClaudeEvent(event, &in, session, time.Now().UnixMilli())
	if ev.Type == "" {
		return nil // unknown hook: nothing to report
	}
	return PostEvent(port.Addr, port.Secret, &ev)
}

// HandleCodexNotify is the body of `cc-fleet-agent codex-notify`: it parses the
// argv[1] JSON, resolves the session and POSTs the event.
func HandleCodexNotify(arg string, port Port) error {
	if strings.TrimSpace(arg) == "" {
		return nil
	}
	var in CodexNotify
	if err := json.Unmarshal([]byte(arg), &in); err != nil {
		return err
	}
	session := ResolveSession(osEnv, tmuxSessionName)
	ev, ok := BuildCodexEvent(&in, session, time.Now().UnixMilli())
	if !ok {
		return nil
	}
	return PostEvent(port.Addr, port.Secret, &ev)
}
