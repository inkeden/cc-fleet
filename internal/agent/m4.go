package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"

	// Register the M4 handlers (sys/proc/svc, files/git/tail, port-forward) and
	// the M6 RustDesk discovery handler (rustdesk.info).
	_ "ccfleet/internal/fileops"
	_ "ccfleet/internal/fwd"
	_ "ccfleet/internal/rustdesk"
	_ "ccfleet/internal/sys"
)

// callM4 dispatches a method registered by an M4 feature package. ok is false
// when no handler is registered, so the caller can report "unknown method".
func (c *conn) callM4(ctx context.Context, method string, params json.RawMessage) (data any, ok bool, err error) {
	h, found := rpcm4.Lookup(method)
	if !found {
		return nil, false, nil
	}
	d, err := h(&m4env{c: c, ctx: ctx}, params)
	return d, true, err
}

// m4env is the rpcm4.Env handed to a handler for one RPC.
type m4env struct {
	c   *conn
	ctx context.Context
}

func (e *m4env) Context() context.Context { return e.ctx }
func (e *m4env) TriggerRefresh()          { e.c.triggerRefresh() }

func (e *m4env) OpenStream(id string) (rpcm4.Stream, error) {
	if id == "" {
		return nil, errors.New("stream id required")
	}
	return e.c.openM4Stream(id)
}

// m4stream frames bytes to the hub as stream_data and ends with stream_close.
// Its context is canceled when the hub sends stream_close for the id.
type m4stream struct {
	c      *conn
	id     string
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
}

func (c *conn) openM4Stream(id string) (*m4stream, error) {
	c.m4mu.Lock()
	defer c.m4mu.Unlock()
	if c.m4streams == nil {
		c.m4streams = map[string]*m4stream{}
	}
	if _, dup := c.m4streams[id]; dup {
		return nil, errors.New("duplicate stream id")
	}
	ctx, cancel := context.WithCancel(c.ctx)
	s := &m4stream{c: c, id: id, ctx: ctx, cancel: cancel}
	c.m4streams[id] = s
	return s, nil
}

func (s *m4stream) Context() context.Context { return s.ctx }

func (s *m4stream) Write(p []byte) (int, error) {
	if s.ctx.Err() != nil {
		return 0, s.ctx.Err()
	}
	// Copy: send marshals asynchronously of the caller's buffer reuse.
	b := make([]byte, len(p))
	copy(b, p)
	if err := s.c.send(&proto.Msg{Type: proto.TypeStreamData, Stream: s.id, Bytes: b}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close ends the stream: cancels its context, drops it from the registry and
// sends one stream_close (with Error when err != nil).
func (s *m4stream) Close(err error) {
	s.once.Do(func() {
		s.cancel()
		s.c.m4mu.Lock()
		delete(s.c.m4streams, s.id)
		s.c.m4mu.Unlock()
		m := &proto.Msg{Type: proto.TypeStreamClose, Stream: s.id}
		if err != nil {
			m.Error = err.Error()
		}
		_ = s.c.send(m)
	})
}

// closeM4StreamFromHub cancels a stream the hub closed (stream_close inbound),
// without sending another stream_close back.
func (c *conn) closeM4StreamFromHub(id string) {
	c.m4mu.Lock()
	s := c.m4streams[id]
	delete(c.m4streams, id)
	c.m4mu.Unlock()
	if s != nil {
		s.once.Do(func() {}) // mark closed so a later Close is a no-op
		s.cancel()
	}
}

// closeAllM4Streams cancels every open M4 stream (connection teardown).
func (c *conn) closeAllM4Streams() {
	c.m4mu.Lock()
	streams := c.m4streams
	c.m4streams = nil
	c.m4mu.Unlock()
	for _, s := range streams {
		s.cancel()
	}
}
