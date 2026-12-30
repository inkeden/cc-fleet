// Package proto defines the wire contract between cc-fleet agents, the hub and
// the web UI. See docs/PROTOCOL.md for the prose version. Changing anything here
// is a contract change: update PROTOCOL.md in the same commit.
package proto

import (
	"encoding/json"
	"regexp"
)

// Version of the agent<->hub protocol. Sent in Hello.
const Version = 1

// Message types on the agent <-> hub WebSocket (/ws/agent). Every frame is one
// JSON-encoded Msg in a text frame.
const (
	// agent -> hub
	TypeHello    = "hello"     // first frame after connect: Machine
	TypeSessions = "sessions"  // full session list of the machine (replaces previous)
	TypeResp     = "resp"      // response to a TypeReq: ID, OK, Error, Data
	TypeTermOut  = "term_out"  // terminal output bytes: Stream, Bytes
	TypeTermExit = "term_exit" // terminal stream ended: Stream, Error (optional)

	// hub -> agent
	TypeReq        = "req"         // RPC request: ID, Method, Params
	TypeTermIn     = "term_in"     // keyboard input for a stream: Stream, Bytes
	TypeTermResize = "term_resize" // Stream, Cols, Rows
	TypeTermClose  = "term_close"  // hub/browser closed the stream: Stream

	// agent -> hub (session recording)
	TypeRec = "rec" // a RecBatch of recorded session bytes (Data)

	// agent -> hub (Claude/Codex activity events)
	TypeEvent = "event" // a SessionEvent (Event)

	// both directions
	TypePing = "ping"
	TypePong = "pong"
)

// RPC methods (TypeReq.Method). The hub only forwards methods in this list.
const (
	MethodSessionCreate   = "session.create"   // CreateParams -> Session
	MethodSessionKill     = "session.kill"     // TargetParams -> {}
	MethodSessionRename   = "session.rename"   // RenameParams -> Session
	MethodSessionSend     = "session.send"     // SendParams -> {}
	MethodSessionSnapshot = "session.snapshot" // SnapshotParams -> Snapshot
	MethodTermOpen        = "term.open"        // TermOpenParams -> {} (then term_out frames)
	MethodVncOpen         = "vnc.open"         // VncOpenParams -> {} (then term_out/term_in frames); only via /ws/vnc
	MethodVncInfo         = "vnc.info"         // {} -> VncInfo (detect a local VNC server for the browser remote desktop)
	MethodVncEnsure       = "vnc.ensure"       // VncEnsureParams -> VncEnsure (one-click: start a loopback VNC server, or guide)
	MethodRecordConfig    = "record.config"    // RecordConfigParams -> {} (hub -> agent)
)

// UserMethods are the methods a logged-in user may call through
// POST /api/machines/{machine}/call. term.open is only reachable via /ws/term.
var UserMethods = map[string]bool{
	MethodSessionCreate:   true,
	MethodSessionKill:     true,
	MethodSessionRename:   true,
	MethodSessionSend:     true,
	MethodSessionSnapshot: true,
	// M4 system control (own machines; admin may target others with owner=).
	// fwd.http is deliberately absent: the hub calls it internally from the
	// /fwd/ proxy, never a user through /api/call.
	MethodSysInfo:    true,
	MethodProcList:   true,
	MethodProcKill:   true,
	MethodSvcList:    true,
	MethodSvcAction:  true,
	MethodFileList:   true,
	MethodFileRead:   true,
	MethodFileWrite:  true,
	MethodFileMkdir:  true,
	MethodFileDelete: true,
	MethodFileMove:   true,
	MethodFileTail:   true,
	MethodGitStatus:  true,
	// M6 RustDesk integration (read-only: reports id/presence for the deep link).
	MethodRustDeskInfo: true,
	// Browser remote desktop: detect a local VNC server. vnc.open is absent on
	// purpose (reachable only via /ws/vnc, like term.open).
	MethodVncInfo: true,
	// Browser remote desktop: one-click start of a loopback VNC server (or a
	// per-OS guide when the agent cannot start one itself). Mutating, so it is a
	// normal authenticated call (own machines; admin may target others via owner=).
	MethodVncEnsure: true,
}

// Session kinds.
const (
	KindTmux   = "tmux"
	KindScreen = "screen"
)

// Msg is the single envelope used on the agent WebSocket. Unused fields are omitted.
type Msg struct {
	Type   string          `json:"type"`
	ID     string          `json:"id,omitempty"`     // req/resp correlation
	Method string          `json:"method,omitempty"` // req
	Params json.RawMessage `json:"params,omitempty"` // req
	OK     bool            `json:"ok,omitempty"`     // resp
	Error  string          `json:"error,omitempty"`  // resp, term_exit
	Data   json.RawMessage `json:"data,omitempty"`   // resp payload

	Stream string `json:"stream,omitempty"` // term_* frames
	Bytes  []byte `json:"bytes,omitempty"`  // term_in / term_out (base64 in JSON)
	Cols   int    `json:"cols,omitempty"`   // term_resize
	Rows   int    `json:"rows,omitempty"`   // term_resize

	Machine  *Machine  `json:"machine,omitempty"`  // hello
	Sessions []Session `json:"sessions,omitempty"` // sessions

	Rec   *RecBatch     `json:"rec,omitempty"`   // TypeRec: recorded session bytes
	Event *SessionEvent `json:"event,omitempty"` // TypeEvent: Claude/Codex activity event

	Update *UpdateNotice `json:"update,omitempty"` // TypeUpdate: a newer agent build is available
}

// SessionEvent is one Claude/Codex activity event, produced by a hook (Claude)
// or the notify program (Codex) on the machine, resolved to a fleet session by
// the agent and forwarded to the hub for status, the events page and push.
type SessionEvent struct {
	ID      string `json:"id,omitempty"`       // agent-assigned unique id, for at-least-once delivery + hub dedup
	Session string `json:"session"`            // fleet session id, "" if the agent could not resolve it
	Agent   string `json:"agent"`              // "claude" | "codex"
	Type    string `json:"type"`               // EventPrompt | EventNotification | EventStop | EventSessionStart | EventSessionEnd | EventTurnComplete | EventPermission
	Notif   string `json:"notif,omitempty"`    // notification_type: "permission_prompt" | "idle_prompt" (Type=notification)
	Status  string `json:"status,omitempty"`   // the Session status this event implies (agent-derived)
	Title   string `json:"title,omitempty"`    // notification title
	Message string `json:"message,omitempty"`  // notification message / last assistant message (<= 500 chars)
	Tool    string `json:"tool,omitempty"`     // permission tool name
	Command string `json:"command,omitempty"`  // permission bash command (<= 300 chars)
	Source  string `json:"source,omitempty"`   // session_start source
	Reason  string `json:"reason,omitempty"`   // session_end reason
	CodeSID string `json:"code_sid,omitempty"` // the AI CLI's own session id (for resume), if known
	T       int64  `json:"t"`                  // unix milliseconds
}

// SessionEvent types.
const (
	EventPrompt       = "prompt"        // UserPromptSubmit -> running
	EventNotification = "notification"  // Notification (see Notif) -> waiting_approval | waiting_input
	EventStop         = "stop"          // Stop -> waiting_input
	EventSessionStart = "session_start" // SessionStart
	EventSessionEnd   = "session_end"   // SessionEnd -> ended
	EventTurnComplete = "turn_complete" // Codex agent-turn-complete -> waiting_input
	EventPermission   = "permission"    // Claude PermissionRequest -> waiting_approval (structured tool/command)
)

// RecBatch is a batch of recording events for one machine, sent by the agent
// as TypeRec. The agent batches events (default up to ~64 KiB or 1s) and
// spools them locally so none are lost across a hub reconnect.
type RecBatch struct {
	Events []RecEvent `json:"events"`
}

// RecEvent is one recorded chunk of a session's byte stream.
type RecEvent struct {
	Session string `json:"session"`        // Session.ID
	Pane    string `json:"pane,omitempty"` // tmux pane id (e.g. "%0"); "" for screen or whole-session
	T       int64  `json:"t"`              // unix milliseconds
	Dir     string `json:"dir"`            // "o" = output (terminal -> user), "i" = input (keys the agent/user typed)
	Data    []byte `json:"data"`           // raw bytes (base64 in JSON)
	Cols    int    `json:"cols,omitempty"` // terminal width at this point; set on the first event and on resize
	Rows    int    `json:"rows,omitempty"` // terminal height; the hub uses the latest size for a new cast segment's header
}

// RecordConfigParams (record.config, hub -> agent) turns recording on or off
// for the whole machine. Agents record every discovered session while Enabled.
type RecordConfigParams struct {
	Enabled bool `json:"enabled"`
}

// Machine describes the host an agent runs on (sent in hello). The hub keys
// machines by the agent token's name, not by these fields.
type Machine struct {
	Hostname     string   `json:"hostname"`
	OS           string   `json:"os"`   // runtime.GOOS
	Arch         string   `json:"arch"` // runtime.GOARCH
	AgentVersion string   `json:"agent_version"`
	Proto        int      `json:"proto"`
	Kinds        []string `json:"kinds"` // session kinds available here, e.g. ["tmux","screen"]
	User         string   `json:"user"`
	Home         string   `json:"home"`
}

// Session is one tmux or screen session on a machine.
type Session struct {
	ID       string `json:"id"`       // "tmux:<name>" or "screen:<pid>.<name>"; stable while the session lives
	Kind     string `json:"kind"`     // tmux | screen
	Name     string `json:"name"`     // tmux session name / screen session name (without pid)
	Attached bool   `json:"attached"` // a client is attached on the machine itself (or via the hub)
	Created  int64  `json:"created"`  // unix seconds, 0 if unknown
	Windows  int    `json:"windows"`  // window count, 0 if unknown
	Cwd      string `json:"cwd"`      // cwd of the foreground process of the active window, "" if unknown
	Command  string `json:"command"`  // foreground command name, e.g. "bash", "claude", "python3"
	Agent    string `json:"agent"`    // "claude" | "codex" | "" — AI CLI detected in the session's process tree
	Preview  string `json:"preview"`  // last non-empty line of the visible screen, ANSI stripped, <= 200 chars

	// Status is the AI session's activity, derived from Claude/Codex hook
	// events by the agent and stamped onto the session during discovery (so it
	// rides along with the session list). "" when unknown / not an AI session.
	Status   string `json:"status,omitempty"`    // StatusRunning | StatusWaitingInput | StatusWaitingApproval | StatusEnded
	StatusAt int64  `json:"status_at,omitempty"` // unix seconds of the last status change

	// ApprovalTool/ApprovalCommand carry the pending permission request's
	// structured context while Status == StatusWaitingApproval, so the web
	// session page can render "approve running <command>?" with buttons.
	// Both "" when no approval is pending. Cleared when status leaves approval.
	ApprovalTool    string `json:"approval_tool,omitempty"`
	ApprovalCommand string `json:"approval_command,omitempty"`
}

// AI session statuses.
const (
	StatusRunning         = "running"          // working on a prompt
	StatusWaitingInput    = "waiting_input"    // finished a turn / idle: the user's turn
	StatusWaitingApproval = "waiting_approval" // a permission prompt is open
	StatusEnded           = "ended"            // the AI CLI exited
)

// CreateParams for session.create. The agent starts the user's login shell in
// a new detached session with Cwd as working directory, then (if Command is
// non-empty) types Command + Enter into it, so the session survives the command.
type CreateParams struct {
	Kind    string `json:"kind"`    // tmux | screen
	Name    string `json:"name"`    // must match NameRe
	Cwd     string `json:"cwd"`     // optional; "" = home. "~" / "~/x" expanded
	Command string `json:"command"` // optional
}

// TargetParams selects one session by Session.ID.
type TargetParams struct {
	Session string `json:"session"`
}

// RenameParams for session.rename.
type RenameParams struct {
	Session string `json:"session"`
	Name    string `json:"name"` // new name, must match NameRe
}

// SendParams for session.send ("quick reply" without attaching). Text is typed
// literally, then each of Keys is pressed, then Enter if Enter is true.
// Keys use the names in KeyNames.
type SendParams struct {
	Session string   `json:"session"`
	Text    string   `json:"text,omitempty"`
	Keys    []string `json:"keys,omitempty"`
	Enter   bool     `json:"enter,omitempty"`
	// Paste wraps Text in a bracketed-paste sequence (ESC[200~ ... ESC[201~)
	// before typing it, so embedded newlines are delivered as one paste rather
	// than submitting each line (matters for multi-line prompts to Claude/Codex
	// in snapshot mode). Enter, if set, is pressed after the paste ends.
	Paste bool `json:"paste,omitempty"`
}

// KeyNames are the named keys SendParams.Keys accepts.
var KeyNames = []string{
	"Enter", "Escape", "Tab", "BSpace", "Up", "Down", "Left", "Right",
	"C-c", "C-d", "C-z", "C-l", "C-r", "C-a", "C-e", "C-u",
	"PageUp", "PageDown", "Home", "End", "Space",
}

// SnapshotParams for session.snapshot.
type SnapshotParams struct {
	Session string `json:"session"`
	Lines   int    `json:"lines,omitempty"` // scrollback lines to include, default 200, max 5000
	ANSI    bool   `json:"ansi,omitempty"`  // keep color escape sequences
}

// Snapshot is the result of session.snapshot.
type Snapshot struct {
	Session string `json:"session"`
	Text    string `json:"text"`
}

// TermOpenParams for term.open. On success the agent responds OK and then sends
// term_out frames with Stream until the attach process exits (term_exit).
type TermOpenParams struct {
	Stream   string `json:"stream"`  // chosen by the hub, unique per agent connection
	Session  string `json:"session"` // Session.ID
	Cols     int    `json:"cols"`
	Rows     int    `json:"rows"`
	ReadOnly bool   `json:"readonly"` // agent drops term_in for this stream (tmux attach -r)
}

// NameRe is the allowed session name pattern for create/rename. No "." or ":":
// tmux rewrites "." to "_" and parses both as window/pane separators in targets.
var NameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ---- Hub HTTP API types (browser <-> hub) ----

// UserRe is the allowed user name pattern.
var UserRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// MachineNameRe is the allowed machine (agent token) name pattern; unique per user.
var MachineNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// MinPasswordLen is the minimum length of a user password.
const MinPasswordLen = 10

// LoginReq is the body of POST /api/login.
type LoginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// MeResp is the body of GET /api/me.
type MeResp struct {
	Username string `json:"username"`
	Role     string `json:"role"` // RoleAdmin | RoleUser
	// HubURL is the configured address for install commands ("" = use the
	// address the browser is on).
	HubURL string `json:"hub_url,omitempty"`
}

// User roles.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// PasswordReq is the body of POST /api/password (change own password).
type PasswordReq struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"` // >= MinPasswordLen
}

// AgentAddReq is the body of POST /api/agents (register a machine).
type AgentAddReq struct {
	Name string `json:"name"` // MachineNameRe, unique per user
}

// AgentAddResp is returned once by POST /api/agents; the token is never shown again.
type AgentAddResp struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

// MachineView is one entry of GET /api/machines.
type MachineView struct {
	Name     string    `json:"name"`    // machine name, unique per user
	Created  int64     `json:"created"` // unix seconds the token was issued
	Online   bool      `json:"online"`
	LastSeen int64     `json:"last_seen"` // unix seconds
	Machine  *Machine  `json:"machine"`   // nil if never connected
	Sessions []Session `json:"sessions"`  // last known; empty when offline
}

// CallReq is the body of POST /api/machines/{machine}/call.
type CallReq struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// CallResp is the response of POST /api/machines/{machine}/call (HTTP 200 even
// when the agent reports an error; HTTP errors are for auth/unknown machine/timeout).
type CallResp struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// Browser terminal WebSocket (/ws/term?machine=&session=&cols=&rows=&readonly=0|1):
//
//	hub -> browser: binary frames = raw terminal output; a text frame
//	                {"type":"exit","error":"..."} right before the hub closes.
//	browser -> hub: binary frames = raw keyboard input;
//	                text frames {"type":"resize","cols":N,"rows":N}.
type BrowserCtl struct {
	Type  string `json:"type"` // resize | exit
	Cols  int    `json:"cols,omitempty"`
	Rows  int    `json:"rows,omitempty"`
	Error string `json:"error,omitempty"`
}

// ---- Admin API types (browser <-> hub, /api/admin/*; admin role only) ----
//
// Non-admins get 404 from every /api/admin/* route, identical to an unknown
// route, so the admin surface is not discoverable. See docs/PROTOCOL.md §6.

// AdminUserView is one entry of GET /api/admin/users.
type AdminUserView struct {
	Name         string `json:"name"`
	Role         string `json:"role"`
	Disabled     bool   `json:"disabled"`
	Created      int64  `json:"created"`
	LastLogin    int64  `json:"last_login"`    // unix seconds, 0 if never
	Machines     int    `json:"machines"`      // registered machine count
	OnlineAgents int    `json:"online_agents"` // currently connected
	LiveSessions int    `json:"live_sessions"` // sessions across online machines
}

// AdminUserReq creates or updates a user (POST /api/admin/users,
// POST /api/admin/users/{name}). Fields are applied when non-empty.
type AdminUserReq struct {
	Name        string `json:"name,omitempty"`         // create only
	Role        string `json:"role,omitempty"`         // RoleAdmin | RoleUser
	Disabled    *bool  `json:"disabled,omitempty"`     // enable/disable
	NewPassword string `json:"new_password,omitempty"` // reset password (>= MinPasswordLen)
	Random      bool   `json:"random,omitempty"`       // generate a password, return it once
}

// AdminUserCreated is returned by POST /api/admin/users (and password reset
// with random=true); Password is shown only once.
type AdminUserCreated struct {
	Name     string `json:"name"`
	Password string `json:"password,omitempty"`
}

// AdminMachineView is one entry of GET /api/admin/machines (all users).
type AdminMachineView struct {
	Owner     string `json:"owner"`
	Recording bool   `json:"recording"` // effective: global switch AND not disabled for this machine
	MachineView
}

// RecordReq is the body of POST /api/admin/machines/{owner}/{name}/record.
type RecordReq struct {
	Enabled bool `json:"enabled"`
}

// AuditQuery is the query string of GET /api/admin/audit (all optional):
//   user, owner, event, machine, method, q (substring), since, until (unix sec),
//   limit (<=500, default 100), before (id, for paging; rows are newest first).
// It is documented here; the handler reads them from the URL.

// AuditRow is one entry of GET /api/admin/audit.
type AuditRow struct {
	ID      int64  `json:"id"`
	Time    string `json:"time"`
	Event   string `json:"event"`
	User    string `json:"user,omitempty"`
	Owner   string `json:"owner,omitempty"`
	IP      string `json:"ip,omitempty"`
	Machine string `json:"machine,omitempty"`
	Method  string `json:"method,omitempty"`
	Session string `json:"session,omitempty"`
	OK      *bool  `json:"ok,omitempty"`
	Error   string `json:"error,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// ActivityReq is the body of POST /api/activity: a batch of page views the
// browser reports as the user navigates. The hub stamps user, ip and time.
type ActivityReq struct {
	Events []ActivityEvent `json:"events"`
}

// ActivityEvent is one page view / UI action.
type ActivityEvent struct {
	T      int64  `json:"t"`                // unix milliseconds (client clock)
	Route  string `json:"route"`            // hash route, e.g. "/m/aws-dev/s/tmux:x"
	Target string `json:"target,omitempty"` // machine/session the route points at
}

// ActivityRow is one entry of GET /api/admin/activity.
type ActivityRow struct {
	ID     int64  `json:"id"`
	Time   string `json:"time"`
	User   string `json:"user"`
	IP     string `json:"ip,omitempty"`
	Route  string `json:"route"`
	Target string `json:"target,omitempty"`
}

// RecordingView is one entry of GET /api/admin/recordings: a recorded session
// segment. Playback is GET /api/admin/recordings/{id}/cast (asciicast v2).
type RecordingView struct {
	ID      int64  `json:"id"`
	Owner   string `json:"owner"`
	Machine string `json:"machine"`
	Session string `json:"session"` // session ID as recorded
	Name    string `json:"name"`    // session name at the time
	Start   int64  `json:"start"`   // unix seconds
	End     int64  `json:"end"`     // unix seconds (0 = still being written)
	Bytes   int64  `json:"bytes"`   // recorded output size
	Cols    int    `json:"cols"`
	Rows    int    `json:"rows"`
}

// StorageInfo is GET /api/admin/storage: data-dir usage and free space.
type StorageInfo struct {
	DataDir    string `json:"data_dir"`
	UsedBytes  int64  `json:"used_bytes"`  // size of the data dir
	FreeBytes  int64  `json:"free_bytes"`  // free space on its filesystem
	TotalBytes int64  `json:"total_bytes"` // filesystem size
	LowSpace   bool   `json:"low_space"`   // free below the configured threshold
}

// Live spectate WebSocket (/ws/watch?owner=&machine=&session=, admin only):
// hub -> browser binary frames = the session's live output bytes (same stream
// that is being recorded); a text frame {"type":"exit"} when it ends. The
// browser sends nothing (spectating is strictly read-only).

// ---- Web Push & events (browser <-> hub) ----

// VapidResp is GET /api/push/vapid: the server's VAPID public key (base64url)
// the browser needs to subscribe. Empty public_key means push is unconfigured.
type VapidResp struct {
	PublicKey string `json:"public_key"`
}

// PushSubscription is the browser PushSubscription JSON (POST /api/push/subscribe;
// POST /api/push/unsubscribe needs only Endpoint). The hub stores it per user.
type PushSubscription struct {
	Endpoint string            `json:"endpoint"`
	Keys     map[string]string `json:"keys"` // "p256dh", "auth"
}

// EventView is one entry of GET /api/events (the user's own machines; admins
// may pass owner=). Query: machine, session, limit (<=200, default 50), before
// (id). Newest first.
type EventView struct {
	ID      int64  `json:"id"`
	Time    string `json:"time"`
	Owner   string `json:"owner,omitempty"` // only set for admin cross-user queries
	Machine string `json:"machine"`
	Session string `json:"session"`
	Name    string `json:"name"`  // session name at the time
	Agent   string `json:"agent"` // claude | codex
	Type    string `json:"type"`
	Notif   string `json:"notif,omitempty"`
	Status  string `json:"status,omitempty"`
	Title   string `json:"title,omitempty"`
	Message string `json:"message,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Command string `json:"command,omitempty"`
}

// ---- M4 system control (hub -> agent RPC; all audited, control recorded) ----

const (
	// Frames for a generic agent->hub byte stream (file.tail), keyed by Stream.
	TypeStreamData  = "stream_data"  // Stream, Bytes
	TypeStreamClose = "stream_close" // Stream, Error (optional); either side

	MethodSysInfo    = "sys.info"    // {} -> SysInfo
	MethodProcList   = "proc.list"   // {} -> ProcList
	MethodProcKill   = "proc.kill"   // ProcKillParams -> {}
	MethodSvcList    = "svc.list"    // SvcListParams -> SvcList
	MethodSvcAction  = "svc.action"  // SvcActionParams -> {}
	MethodFileList   = "file.list"   // FileListParams -> FileList
	MethodFileRead   = "file.read"   // FileReadParams -> FileContent
	MethodFileWrite  = "file.write"  // FileWriteParams -> FileWriteResult
	MethodFileMkdir  = "file.mkdir"  // FilePathParams -> {}
	MethodFileDelete = "file.delete" // FileDeleteParams -> {}
	MethodFileMove   = "file.move"   // FileMoveParams -> {}
	MethodFileTail   = "file.tail"   // FileTailParams -> {} then stream_data frames
	MethodGitStatus  = "git.status"  // FilePathParams -> GitStatus
	MethodFwdHTTP    = "fwd.http"    // FwdHTTPParams -> FwdHTTPResult (hub-internal; not a UserMethod)
)

// SysInfo is a one-shot system metrics snapshot (sys.info).
type SysInfo struct {
	Hostname  string     `json:"hostname"`
	OS        string     `json:"os"`   // runtime.GOOS
	Arch      string     `json:"arch"` // runtime.GOARCH
	Kernel    string     `json:"kernel,omitempty"`
	Uptime    int64      `json:"uptime"` // seconds
	CPUCount  int        `json:"cpu_count"`
	CPUPct    float64    `json:"cpu_pct"`   // 0..100 over a short sample
	Load      [3]float64 `json:"load"`      // 1/5/15 min (0 on platforms without it)
	MemTotal  uint64     `json:"mem_total"` // bytes
	MemUsed   uint64     `json:"mem_used"`
	MemAvail  uint64     `json:"mem_avail"`
	SwapTotal uint64     `json:"swap_total"`
	SwapUsed  uint64     `json:"swap_used"`
	Disks     []DiskInfo `json:"disks"`
}

// DiskInfo is one mounted filesystem in SysInfo.
type DiskInfo struct {
	Mount string `json:"mount"`
	FS    string `json:"fs,omitempty"`
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
	Used  uint64 `json:"used"`
}

// ProcList is the process table (proc.list).
type ProcList struct {
	Procs []ProcInfo `json:"procs"`
}

// ProcInfo is one process. UI builds the tree from PPID.
type ProcInfo struct {
	PID     int     `json:"pid"`
	PPID    int     `json:"ppid"`
	User    string  `json:"user,omitempty"`
	PCPU    float64 `json:"pcpu"` // percent
	PMem    float64 `json:"pmem"` // percent
	RSS     uint64  `json:"rss"`  // bytes
	State   string  `json:"state,omitempty"`
	Started int64   `json:"started,omitempty"` // unix seconds
	Command string  `json:"command"`           // full command line (args joined)
}

// ProcKillParams signals a process (proc.kill). Signal is a name (TERM, KILL,
// INT, HUP) or number; empty means TERM.
type ProcKillParams struct {
	PID    int    `json:"pid"`
	Signal string `json:"signal,omitempty"`
}

// SvcListParams scopes svc.list. Scope is "user" (systemctl --user / per-user
// launchd) or "system"; empty means "user".
type SvcListParams struct {
	Scope string `json:"scope,omitempty"`
}

// SvcList is the service list (svc.list).
type SvcList struct {
	Scope    string    `json:"scope"`
	Manager  string    `json:"manager"` // systemd | launchd | none
	Services []SvcInfo `json:"services"`
}

// SvcInfo is one service unit.
type SvcInfo struct {
	Name        string `json:"name"`
	Load        string `json:"load,omitempty"`    // loaded | not-found | ...
	Active      string `json:"active,omitempty"`  // active | inactive | failed
	Sub         string `json:"sub,omitempty"`     // running | exited | dead | ...
	Enabled     string `json:"enabled,omitempty"` // enabled | disabled | static
	Description string `json:"description,omitempty"`
}

// SvcActionParams acts on a service (svc.action). Action is start | stop |
// restart | enable | disable. Scope as in SvcListParams.
type SvcActionParams struct {
	Name   string `json:"name"`
	Scope  string `json:"scope,omitempty"`
	Action string `json:"action"`
}

// FilePathParams names a single path (file.mkdir, git.status).
type FilePathParams struct {
	Path string `json:"path"`
}

// FileListParams lists a directory (file.list).
type FileListParams struct {
	Path string `json:"path"`
}

// FileList is a directory listing (file.list).
type FileList struct {
	Path    string      `json:"path"` // absolute, cleaned
	Parent  string      `json:"parent,omitempty"`
	Entries []FileEntry `json:"entries"`
}

// FileEntry is one directory entry.
type FileEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Mode    string `json:"mode"`  // e.g. "-rw-r--r--"
	ModTime int64  `json:"mtime"` // unix seconds
	IsDir   bool   `json:"dir,omitempty"`
	Symlink string `json:"symlink,omitempty"` // link target, if a symlink
}

// FileReadParams reads a file slice (file.read). Offset/Limit in bytes; Limit
// 0 means the server default cap.
type FileReadParams struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset,omitempty"`
	Limit  int64  `json:"limit,omitempty"`
}

// FileContent is a file slice (file.read). Data is base64 (JSON []byte).
type FileContent struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"` // total file size
	Offset  int64  `json:"offset"`
	EOF     bool   `json:"eof"`
	Data    []byte `json:"data"`
	Binary  bool   `json:"binary,omitempty"` // content looks non-text
	Mode    string `json:"mode,omitempty"`
	ModTime int64  `json:"mtime,omitempty"`
}

// FileWriteParams creates or overwrites a file (file.write). Backup copies any
// existing file to path+".bak" first. Mode is octal like "0644" (default 0644).
type FileWriteParams struct {
	Path   string `json:"path"`
	Data   []byte `json:"data"`
	Mode   string `json:"mode,omitempty"`
	Backup bool   `json:"backup,omitempty"`
}

// FileWriteResult reports a write (file.write).
type FileWriteResult struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Backup string `json:"backup,omitempty"` // backup path, if one was made
}

// FileDeleteParams removes a path (file.delete). Recursive is required to
// remove a non-empty directory.
type FileDeleteParams struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive,omitempty"`
}

// FileMoveParams renames/moves (file.move).
type FileMoveParams struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// FileTailParams starts tailing a file (file.tail). Stream is the caller's id
// for the stream_data/stream_close frames. Lines is how many trailing lines to
// replay first (default 200); Follow keeps streaming appended bytes.
type FileTailParams struct {
	Path   string `json:"path"`
	Stream string `json:"stream"`
	Lines  int    `json:"lines,omitempty"`
	Follow bool   `json:"follow,omitempty"`
}

// GitStatus is a repo summary (git.status). Repo is false when Path is not in
// a git work tree.
type GitStatus struct {
	Repo       bool       `json:"repo"`
	Root       string     `json:"root,omitempty"`
	Branch     string     `json:"branch,omitempty"`
	Upstream   string     `json:"upstream,omitempty"`
	Ahead      int        `json:"ahead,omitempty"`
	Behind     int        `json:"behind,omitempty"`
	Files      []GitFile  `json:"files,omitempty"`
	LastCommit *GitCommit `json:"last_commit,omitempty"`
}

// GitFile is one changed path in GitStatus (porcelain xy codes).
type GitFile struct {
	Path string `json:"path"`
	XY   string `json:"xy"` // two-letter status, e.g. " M", "??", "A "
}

// GitCommit is the most recent commit in GitStatus.
type GitCommit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	Time    int64  `json:"time"` // unix seconds
}

// FwdHTTPParams is one proxied HTTP request to a local port (fwd.http,
// hub-internal). The agent dials 127.0.0.1:Port and returns the response.
type FwdHTTPParams struct {
	Port   int                 `json:"port"`
	Method string              `json:"method"`
	Path   string              `json:"path"` // path + raw query
	Header map[string][]string `json:"header,omitempty"`
	Body   []byte              `json:"body,omitempty"`
}

// FwdHTTPResult is the proxied response (fwd.http).
type FwdHTTPResult struct {
	Status int                 `json:"status"`
	Header map[string][]string `json:"header,omitempty"`
	Body   []byte              `json:"body,omitempty"`
}

// ForwardView is one port-forward preview (admin API).
type ForwardView struct {
	Token   string `json:"token"`
	Owner   string `json:"owner,omitempty"`
	Machine string `json:"machine"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	Created string `json:"created"`
	Expires string `json:"expires"`
}

// ---- M5 agent auto-update (hub -> agent push + signed manifest) ----

// TypeUpdate is a hub->agent frame telling the agent a newer signed release is
// available (the hub compares the agent's hello AgentVersion to its --dist
// release). The agent then fetches and verifies the manifest itself.
const TypeUpdate = "update"

// UpdateNotice is the TypeUpdate payload (Msg.Update). The agent fetches the
// signed ReleaseManifest from ManifestURL, verifies its signature with the
// release public key built into the agent, and if Version differs self-replaces
// from the artifact for its os/arch, then exits so the service manager restarts
// it on the new binary.
type UpdateNotice struct {
	Version     string `json:"version"`
	ManifestURL string `json:"manifest_url"` // e.g. "/dl/manifest.json"
}

// ReleaseManifest is the signed release descriptor served (public) at
// /dl/manifest.json. Sig is base64(Ed25519) over the canonical JSON of the
// manifest with Sig set to "". Artifacts are keyed by "<os>/<arch>".
type ReleaseManifest struct {
	Version   string                     `json:"version"`
	Artifacts map[string]ReleaseArtifact `json:"artifacts"`
	Sig       string                     `json:"sig,omitempty"`
}

// ReleaseArtifact is one platform's binary in a ReleaseManifest.
type ReleaseArtifact struct {
	File   string `json:"file"`   // served at /dl/<file>
	SHA256 string `json:"sha256"` // hex-encoded SHA-256 of the binary
}

// ---- M6: offline event backfill + RustDesk integration ----

// TypeEventAck is a hub->agent ack for one delivered SessionEvent: Msg.ID carries
// the event's SessionEvent.ID. The agent advances its event spool past an acked
// id and resends everything after the last ack on reconnect; the hub dedups by
// id, so delivery is at-least-once without duplicate rows.
const TypeEventAck = "event_ack"

// MethodRustDeskInfo reports whether RustDesk is installed on the machine and
// its device id, so the web UI can offer a one-click "open remote desktop"
// deep link (rustdesk://<id>) to a self-hosted RustDesk. User-callable.
const MethodRustDeskInfo = "rustdesk.info"

// RustDeskInfo is the MethodRustDeskInfo result.
type RustDeskInfo struct {
	Installed bool   `json:"installed"`
	ID        string `json:"id,omitempty"`      // RustDesk device id (digits), empty if unknown
	Version   string `json:"version,omitempty"` // rustdesk --version, if resolvable
	Note      string `json:"note,omitempty"`    // human note when id/version could not be read
}

// VncOpenParams for vnc.open. The agent dials a loopback VNC server and bridges
// it to the browser's noVNC client, reusing the term_in/term_out/term_exit byte
// frames (like file.tail reuses stream_data). Only loopback is dialed: the
// agent never connects to an arbitrary host, so Port is the only knob.
type VncOpenParams struct {
	Stream string `json:"stream"` // stream id (hub-assigned, like term.open)
	Port   int    `json:"port"`   // loopback VNC port; 0 means the default 5900
}

// VncInfo is the MethodVncInfo result: whether a local VNC server looks
// reachable, so the web UI can offer "browser remote desktop" and, when it is
// not up, a per-OS hint for turning one on.
type VncInfo struct {
	Available bool   `json:"available"`      // a loopback VNC server accepted a TCP connection
	Port      int    `json:"port,omitempty"` // the port that answered (e.g. 5900)
	OS        string `json:"os,omitempty"`   // runtime.GOOS, so the UI can tailor the hint
	Note      string `json:"note,omitempty"` // human hint (how to enable a VNC server) when unavailable
}

// VncEnsureParams for vnc.ensure: the desired loopback port (0 means 5900).
type VncEnsureParams struct {
	Port int `json:"port,omitempty"`
}

// VncEnsure is the MethodVncEnsure result. vnc.ensure tries to make a loopback
// VNC server reachable with one click: on Linux it can start x11vnc itself
// (loopback-only); where the agent cannot (needs admin, no install, no GUI) it
// reports what is missing plus a copy-paste Command so the user can finish.
// The server is ALWAYS bound to 127.0.0.1 — the port is the only knob — so this
// never opens the desktop to the network; access stays gated by cc-fleet auth.
type VncEnsure struct {
	Ready   bool   `json:"ready"`             // a loopback VNC server is now listening
	Port    int    `json:"port,omitempty"`    // the loopback port it is on
	OS      string `json:"os,omitempty"`      // runtime.GOOS
	Action  string `json:"action,omitempty"`  // "already-running" | "started" | "none"
	Need    string `json:"need,omitempty"`    // what blocks readiness: "install" | "manual" | "display" | ""
	Command string `json:"command,omitempty"` // a copy-paste command for the user when Need != ""
	Note    string `json:"note,omitempty"`    // human-readable Chinese explanation
}
