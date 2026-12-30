package fileops

import (
	"encoding/json"
	"io"
	"os"
	"time"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

const (
	defaultTailLines = 200
	tailReplayCap    = 256 << 10 // most bytes scanned for the trailing-lines replay
	tailPollInterval = 500 * time.Millisecond
	tailReadChunk    = 64 << 10
)

// handleFileTail opens the stream and starts the tail goroutine, then returns
// immediately. If the stream cannot be opened (bad/duplicate id) it fails
// without spawning anything.
func handleFileTail(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FileTailParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	s, err := env.OpenStream(p.Stream)
	if err != nil {
		return nil, err
	}
	lines := p.Lines
	if lines <= 0 {
		lines = defaultTailLines
	}
	go runTail(s, abs, lines, p.Follow)
	return struct{}{}, nil
}

// runTail replays the last `lines` lines, then (if follow) polls for appended
// bytes every tailPollInterval and streams them, until the stream's context is
// canceled. That context (from env.OpenStream) is based on the connection, not
// the short-lived request context — the RPC returns as soon as the goroutine is
// spawned, so binding follow to the request context would stop it at once. It
// always closes the stream on return, so no goroutine leaks.
func runTail(s rpcm4.Stream, path string, lines int, follow bool) {
	var retErr error
	defer func() { s.Close(retErr) }()

	f, err := os.Open(path)
	if err != nil {
		retErr = err
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		retErr = err
		return
	}
	size := fi.Size()

	replay, err := tailReplay(f, size, lines)
	if err != nil {
		retErr = err
		return
	}
	if len(replay) > 0 {
		if _, err := s.Write(replay); err != nil {
			retErr = err
			return
		}
	}
	offset := size

	if !follow {
		return
	}

	ctx := s.Context()
	ticker := time.NewTicker(tailPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fi, err := f.Stat()
			if err != nil {
				retErr = err
				return
			}
			nsize := fi.Size()
			if nsize < offset {
				// File shrank (truncated/rotated); restart from the top.
				offset = 0
			}
			for offset < nsize {
				// Bail out between chunks if the stream was closed.
				select {
				case <-ctx.Done():
					return
				default:
				}
				buf := make([]byte, tailReadChunk)
				n, rerr := f.ReadAt(buf, offset)
				if n > 0 {
					if _, werr := s.Write(buf[:n]); werr != nil {
						retErr = werr
						return
					}
					offset += int64(n)
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					retErr = rerr
					return
				}
			}
		}
	}
}

// tailReplay returns the bytes of the last `lines` lines of the file, scanning
// at most tailReplayCap bytes from the end so a huge file stays bounded. A
// single trailing newline is not counted as a line separator.
func tailReplay(f *os.File, size int64, lines int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	searchStart := int64(0)
	if size > tailReplayCap {
		searchStart = size - tailReplayCap
	}
	buf := make([]byte, size-searchStart)
	n, err := f.ReadAt(buf, searchStart)
	if err != nil && err != io.EOF {
		return nil, err
	}
	buf = buf[:n]
	start := 0
	count := 0
	end := len(buf)
	for i := end - 1; i >= 0; i-- {
		if buf[i] != '\n' {
			continue
		}
		if i == end-1 {
			continue // trailing newline, not a separator
		}
		count++
		if count == lines {
			start = i + 1
			break
		}
	}
	return buf[start:], nil
}
