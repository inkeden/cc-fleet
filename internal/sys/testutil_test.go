package sys

import (
	"context"
	"errors"

	"ccfleet/internal/rpcm4"
)

// testEnv is a minimal rpcm4.Env for exercising handlers in tests. It supplies
// a context and refuses streams (the sys handlers never open one).
type testEnv struct {
	ctx context.Context
}

func newTestEnv() testEnv { return testEnv{ctx: context.Background()} }

func (e testEnv) Context() context.Context { return e.ctx }
func (e testEnv) TriggerRefresh()          {}
func (e testEnv) OpenStream(string) (rpcm4.Stream, error) {
	return nil, errors.New("streams unsupported in tests")
}
