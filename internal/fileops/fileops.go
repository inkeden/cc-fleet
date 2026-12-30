// Package fileops implements the agent-side M4 file and git handlers
// (file.list/read/write/mkdir/delete/move/tail, git.status). file.tail is a
// streaming handler that writes stream_data frames via env.OpenStream until the
// hub closes the stream. Handlers register with rpcm4.
package fileops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

// Read caps. A file.read with limit<=0 returns at most defaultReadCap bytes; no
// single read returns more than maxReadCap. Because proto.FileContent has no
// "truncated" field, a short read (cap reached before end of file) is signalled
// by EOF=false, which tells the caller to request the next slice.
const (
	defaultReadCap = 1 << 20 // 1 MiB
	maxReadCap     = 8 << 20 // 8 MiB
)

func init() {
	rpcm4.Register(proto.MethodFileList, handleFileList)
	rpcm4.Register(proto.MethodFileRead, handleFileRead)
	rpcm4.Register(proto.MethodFileWrite, handleFileWrite)
	rpcm4.Register(proto.MethodFileMkdir, handleFileMkdir)
	rpcm4.Register(proto.MethodFileDelete, handleFileDelete)
	rpcm4.Register(proto.MethodFileMove, handleFileMove)
	rpcm4.Register(proto.MethodFileTail, handleFileTail)
	rpcm4.Register(proto.MethodGitStatus, handleGitStatus)
}

// cleanAbs turns path into an absolute, cleaned path. An empty path resolves to
// the current directory.
func cleanAbs(path string) (string, error) {
	if path == "" {
		path = "."
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func handleFileList(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FileListParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := &proto.FileList{Path: abs}
	if parent := filepath.Dir(abs); parent != abs {
		out.Parent = parent
	}
	for _, de := range des {
		full := filepath.Join(abs, de.Name())
		// Lstat so we describe the symlink itself, not its target.
		li, err := os.Lstat(full)
		if err != nil {
			continue // entry vanished or unreadable; skip it
		}
		fe := proto.FileEntry{
			Name:    de.Name(),
			Size:    li.Size(),
			Mode:    li.Mode().String(),
			ModTime: li.ModTime().Unix(),
			IsDir:   li.IsDir(),
		}
		if li.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(full); err == nil {
				fe.Symlink = target
			}
		}
		out.Entries = append(out.Entries, fe)
	}
	// Directories first, then by name.
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		return a.Name < b.Name
	})
	return out, nil
}

func handleFileRead(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FileReadParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("is a directory: %s", abs)
	}
	size := fi.Size()
	offset := p.Offset
	if offset < 0 {
		offset = 0
	}
	limit := p.Limit
	if limit <= 0 {
		limit = defaultReadCap
	}
	if limit > maxReadCap {
		limit = maxReadCap
	}
	out := &proto.FileContent{
		Path:    abs,
		Size:    size,
		Offset:  offset,
		Mode:    fi.Mode().String(),
		ModTime: fi.ModTime().Unix(),
		Data:    []byte{},
	}
	if offset >= size {
		out.EOF = true
		return out, nil
	}
	toRead := size - offset
	if toRead > limit {
		toRead = limit
	}
	buf := make([]byte, toRead)
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, err
	}
	buf = buf[:n]
	out.Data = buf
	out.EOF = offset+int64(n) >= size
	out.Binary = looksBinary(buf)
	return out, nil
}

// looksBinary is a heuristic: a NUL byte, or more than 30% non-printable bytes
// in the first 8 KiB, means "not text". Multi-byte UTF-8 (>= 0x80) does not
// count as non-printable.
func looksBinary(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	sample := b
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	nonPrint := 0
	for _, c := range sample {
		switch c {
		case '\t', '\n', '\r', '\f', '\v':
			continue
		}
		if c < 0x20 || c == 0x7f {
			nonPrint++
		}
	}
	return nonPrint*100/len(sample) > 30
}

func handleFileWrite(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FileWriteParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	mode := os.FileMode(0o644)
	if p.Mode != "" {
		m, err := strconv.ParseUint(p.Mode, 8, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid mode %q: %w", p.Mode, err)
		}
		mode = os.FileMode(m)
	}
	out := &proto.FileWriteResult{Path: abs}
	if p.Backup {
		if _, err := os.Stat(abs); err == nil {
			bak := abs + ".bak"
			if err := copyFile(abs, bak); err != nil {
				return nil, fmt.Errorf("backup failed: %w", err)
			}
			out.Backup = bak
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return nil, err
	}
	n, werr := f.Write(p.Data)
	cerr := f.Close()
	if werr != nil {
		return nil, werr
	}
	if cerr != nil {
		return nil, cerr
	}
	// O_CREATE only applies mode when the file is newly created; for an existing
	// file the old bits are kept. When the caller gave an explicit mode, honor
	// it with a Chmod so the documented behavior holds on overwrite too.
	if p.Mode != "" {
		if err := os.Chmod(abs, mode); err != nil {
			return nil, err
		}
	}
	out.Size = int64(n)
	return out, nil
}

func handleFileMkdir(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FilePathParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

func handleFileDelete(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FileDeleteParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Path) == "" {
		return nil, errors.New("refusing to delete an empty path")
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	if abs == "/" {
		return nil, errors.New("refusing to delete the root path")
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return nil, err // existence check
	}
	if fi.IsDir() && !p.Recursive {
		des, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		if len(des) > 0 {
			return nil, fmt.Errorf("directory not empty (set recursive): %s", abs)
		}
	}
	if p.Recursive {
		err = os.RemoveAll(abs)
	} else {
		err = os.Remove(abs)
	}
	if err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

func handleFileMove(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FileMoveParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	from, err := cleanAbs(p.From)
	if err != nil {
		return nil, err
	}
	to, err := cleanAbs(p.To)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(from, to); err != nil {
		// Cross-device rename fails with EXDEV; fall back to copy+remove.
		if errors.Is(err, syscall.EXDEV) {
			if cerr := copyPath(from, to); cerr != nil {
				return nil, cerr
			}
			if rerr := os.RemoveAll(from); rerr != nil {
				return nil, rerr
			}
			return struct{}{}, nil
		}
		return nil, err
	}
	return struct{}{}, nil
}

// copyFile copies a regular file's contents, preserving its permission bits.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyPath copies a file or directory tree (best-effort, for the cross-device
// move fallback). Symlinks and special files are not specially handled.
func copyPath(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return copyFile(src, dst)
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm())
		}
		return copyFile(path, target)
	})
}
