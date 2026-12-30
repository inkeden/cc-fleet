package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// spoolOwnerFile marks a spool directory with a hash of the token its contents
// were recorded under.
const spoolOwnerFile = "owner"

// claimSpools makes sure the spool directories only hold data recorded under
// token. A machine can be moved to another cc-fleet account by giving its
// agent a new token; what it recorded for the previous account and has not
// delivered yet must not end up in the new one, so it is dropped. Directories
// without a mark (from before marks existed) are kept and marked.
func claimSpools(token string, dirs ...string) error {
	sum := sha256.Sum256([]byte("cc-fleet spool\n" + token))
	want := hex.EncodeToString(sum[:])
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		mark := filepath.Join(dir, spoolOwnerFile)
		b, err := os.ReadFile(mark)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err == nil {
			if strings.TrimSpace(string(b)) == want {
				continue
			}
			if err := emptySpool(dir); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(mark+".tmp", []byte(want+"\n"), 0o600); err != nil {
			return err
		}
		if err := os.Rename(mark+".tmp", mark); err != nil {
			return err
		}
	}
	return nil
}

// emptySpool discards everything recorded so far. Files are truncated rather
// than removed because running sessions (cc-fleet-agent rec) keep appending to
// theirs. The offset sidecars (*.head) are clamped to the file size on open,
// but a stale one could skip new data later, so they go.
func emptySpool(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		switch {
		case d.IsDir() || d.Name() == spoolOwnerFile:
			return nil
		case strings.HasSuffix(path, ".head"):
			err = os.Remove(path)
		case strings.HasSuffix(path, ".ndjson"), strings.HasSuffix(path, ".ndjson.closed"):
			err = os.Truncate(path, 0)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}
