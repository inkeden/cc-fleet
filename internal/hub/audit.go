package hub

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

// AuditEvent is one line of audit.jsonl.
type AuditEvent struct {
	Time    string          `json:"time"`
	Event   string          `json:"event"`           // login_ok | login_fail | login_locked | logout | password_change | agent_add | agent_revoke | call | term_open | term_close | agent_connect | agent_disconnect
	User    string          `json:"user"`            // acting user (login name; for agent events the owner)
	Owner   string          `json:"owner,omitempty"` // owner of the agent (agent_connect / agent_disconnect)
	IP      string          `json:"ip,omitempty"`
	Machine string          `json:"machine,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Session string          `json:"session,omitempty"`
	Stream  string          `json:"stream,omitempty"`
	OK      *bool           `json:"ok,omitempty"`
	Error   string          `json:"error,omitempty"`
	Detail  string          `json:"detail,omitempty"`
}

// maxAuditParams bounds how much of a call's params is written to the log.
const maxAuditParams = 4096

type auditLog struct {
	mu   sync.Mutex
	f    *os.File
	path string
	db   *db // fleet.db; the source of truth for reads. nil disables DB writes.
}

func openAudit(path string) (*auditLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Chmod(0o600)
	return &auditLog{f: f, path: path}, nil
}

// write records one event to both fleet.db (source of truth for reads) and the
// audit.jsonl cold-backup append log.
func (a *auditLog) write(e AuditEvent) {
	if a == nil {
		return
	}
	e.Time = time.Now().UTC().Format(time.RFC3339Nano)
	if len(e.Params) > maxAuditParams || (len(e.Params) > 0 && !json.Valid(e.Params)) {
		s, _ := json.Marshal(truncate(string(e.Params), maxAuditParams))
		e.Params = s
	}
	if a.db != nil {
		if err := a.db.insertAudit(e); err != nil {
			log.Printf("audit: db insert: %v", err)
		}
	}
	b, err := json.Marshal(e)
	if err != nil {
		log.Printf("audit: marshal: %v", err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := a.f.Write(append(b, '\n')); err != nil {
		log.Printf("audit: write %s: %v", a.path, err)
	}
}

func (a *auditLog) close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.f.Close()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}

func boolp(b bool) *bool { return &b }
