//go:build !unix

package hub

// lockFile is a no-op where flock is unavailable; the in-process mutex in
// Store still serialises updates of one process.
func lockFile(string) (func(), error) { return func() {}, nil }
