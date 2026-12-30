package events

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"ccfleet/internal/proto"
)

// maxEventBody bounds a POSTed event body.
const maxEventBody = 1 << 20

// Server is the agent's loopback event port. The hook/codex-notify subcommands
// POST SessionEvents to POST /event; the server updates the status table,
// forwards each event to the hub and nudges a session resend on a change.
type Server struct {
	table    *Table
	forward  func(*proto.SessionEvent) // send a TypeEvent to the hub (may drop)
	onChange func()                    // ask the agent to resend sessions soon
	logf     func(string, ...any)
	secret   string // required of every caller when set (see UsePortFile)
	pf       *portClaim

	ln  net.Listener
	srv *http.Server
}

// NewServer builds a Server. forward and onChange may be nil (tests). logf
// defaults to a no-op.
func NewServer(table *Table, forward func(*proto.SessionEvent), onChange func(), logf func(string, ...any)) *Server {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	s := &Server{table: table, forward: forward, onChange: onChange, logf: logf}
	mux := http.NewServeMux()
	mux.HandleFunc("/event", s.handleEvent)
	mux.HandleFunc("/ping", s.handlePing)
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	return s
}

// Start binds addr (which must be loopback) and serves in the background. On a
// bind error it returns the error; the agent logs it and keeps running without
// the event port.
func (s *Server) Start(addr string) error {
	if err := checkLoopback(addr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.ln = ln
	if s.pf != nil {
		s.pf.start(Port{Addr: ln.Addr().String(), Secret: s.secret})
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logf("events: server stopped: %v", err)
		}
	}()
	return nil
}

// Addr returns the actual listening address ("" before Start).
func (s *Server) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Close stops the server.
func (s *Server) Close() error {
	if s.pf != nil {
		s.pf.stop()
	}
	if s.srv == nil {
		return nil
	}
	return s.srv.Close()
}

func (s *Server) handleEvent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.allowed(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEventBody))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	var ev proto.SessionEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.Ingest(&ev)
	w.WriteHeader(http.StatusNoContent)
}

// Ingest applies one SessionEvent through the same path as a POSTed event:
// update the status table, forward it to the hub, and nudge a session resend on
// a change. The agent uses it to inject events detected locally (e.g. a Codex
// approval seen in the output stream; see record/osc9.go) without a round trip
// through the loopback port. Safe for concurrent callers.
func (s *Server) Ingest(ev *proto.SessionEvent) {
	if ev == nil {
		return
	}
	if ev.T == 0 {
		ev.T = time.Now().UnixMilli()
	}
	changed := s.table.Apply(ev)
	if s.forward != nil {
		s.forward(ev)
	}
	if changed && s.onChange != nil {
		s.onChange()
	}
}

// checkLoopback rejects a non-loopback bind address so the event port never
// listens where another host could reach it.
func checkLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid event address %q: %w", addr, err)
	}
	if host == "" || host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("event address %q is not loopback", addr)
	}
	return nil
}
