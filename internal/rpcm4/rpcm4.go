// Package rpcm4 is a tiny registry that lets the agent's M4 feature packages
// (sys, fileops, fwd) plug RPC handlers into the agent connection without the
// agent package importing them (which would cycle) or them importing the agent.
// The agent provides an Env at call time; handlers are registered from each
// package's init via Register.
package rpcm4

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

// Handler runs one RPC. It returns the result to marshal into the resp Data, or
// an error. A streaming handler (file.tail) returns promptly after starting a
// goroutine that writes to a Stream from env.OpenStream.
type Handler func(env Env, params json.RawMessage) (any, error)

// Stream is an agent->hub byte stream (file.tail), framed as stream_data and
// terminated by stream_close. Its Context is canceled when the hub closes the
// stream, so a follow loop should stop when Context().Done() fires.
type Stream interface {
	Write(p []byte) (int, error)
	Context() context.Context
	Close(err error) // sends stream_close once; safe to call repeatedly
}

// Env is what a handler may do against the live connection.
type Env interface {
	// Context is canceled when the RPC (or the connection) ends.
	Context() context.Context
	// OpenStream registers a stream by id (from the request params) and returns
	// a Stream; a nil/empty or duplicate id is an error.
	OpenStream(id string) (Stream, error)
	// TriggerRefresh asks the agent to rediscover sessions soon.
	TriggerRefresh()
}

var (
	mu  sync.RWMutex
	reg = map[string]Handler{}
)

// Register adds a handler for method. It panics on a duplicate, so collisions
// surface at startup.
func Register(method string, h Handler) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := reg[method]; dup {
		panic(fmt.Sprintf("rpcm4: duplicate handler for %q", method))
	}
	reg[method] = h
}

// Lookup returns the handler for method, if any.
func Lookup(method string) (Handler, bool) {
	mu.RLock()
	defer mu.RUnlock()
	h, ok := reg[method]
	return h, ok
}
