package sys

// A tiny process-wide cache for uid -> user name resolution, so a proc.list
// over hundreds of processes does not hit os/user (and the name service) once
// per process.

import (
	"os/user"
	"strconv"
	"sync"
)

var (
	userMu    sync.Mutex
	userCache = map[uint32]string{}
)

// userName returns the login name for uid, falling back to the decimal uid if
// it cannot be resolved. Results (including the fallback) are cached.
func userName(uid uint32) string {
	userMu.Lock()
	if name, ok := userCache[uid]; ok {
		userMu.Unlock()
		return name
	}
	userMu.Unlock()

	name := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(name); err == nil && u.Username != "" {
		name = u.Username
	}

	userMu.Lock()
	userCache[uid] = name
	userMu.Unlock()
	return name
}
