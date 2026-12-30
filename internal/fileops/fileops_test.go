package fileops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

// --- mock Env / Stream -------------------------------------------------------

type mockStream struct {
	mu       sync.Mutex
	buf      []byte
	ctx      context.Context
	cancel   context.CancelFunc
	closed   bool
	closeErr error
}

func newMockStream() *mockStream {
	ctx, cancel := context.WithCancel(context.Background())
	return &mockStream{ctx: ctx, cancel: cancel}
}

func (s *mockStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	return len(p), nil
}

func (s *mockStream) Context() context.Context { return s.ctx }

func (s *mockStream) Close(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.closeErr = err
	}
}

func (s *mockStream) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.buf...)
}

func (s *mockStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type mockEnv struct {
	ctx    context.Context
	stream *mockStream
}

func (e *mockEnv) Context() context.Context { return e.ctx }
func (e *mockEnv) OpenStream(id string) (rpcm4.Stream, error) {
	if id == "" {
		return nil, context.Canceled
	}
	return e.stream, nil
}
func (e *mockEnv) TriggerRefresh() {}

func newEnv() *mockEnv { return &mockEnv{ctx: context.Background()} }

func raw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return b
}

// --- file.list ---------------------------------------------------------------

func TestFileListSortAndSymlink(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "b.txt"), "b")
	mustWrite(t, filepath.Join(dir, "a.txt"), "a")
	if err := os.Mkdir(filepath.Join(dir, "zdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a.txt"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	res, err := handleFileList(newEnv(), raw(t, proto.FileListParams{Path: dir}))
	if err != nil {
		t.Fatal(err)
	}
	fl := res.(*proto.FileList)
	if fl.Path != dir {
		t.Errorf("path = %q, want %q", fl.Path, dir)
	}
	if fl.Parent != filepath.Dir(dir) {
		t.Errorf("parent = %q, want %q", fl.Parent, filepath.Dir(dir))
	}
	// Directories first (adir, zdir), then files by name.
	var names []string
	var linkTarget string
	for _, e := range fl.Entries {
		names = append(names, e.Name)
		if e.Name == "link" {
			linkTarget = e.Symlink
		}
	}
	want := []string{"adir", "zdir", "a.txt", "b.txt", "link"}
	if len(names) != len(want) {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("entries = %v, want %v", names, want)
		}
	}
	if linkTarget == "" {
		t.Errorf("symlink target not reported")
	}
}

func TestFileListParentEmptyForRoot(t *testing.T) {
	res, err := handleFileList(newEnv(), raw(t, proto.FileListParams{Path: "/"}))
	if err != nil {
		t.Fatal(err)
	}
	if p := res.(*proto.FileList).Parent; p != "" {
		t.Errorf("root parent = %q, want empty", p)
	}
}

func TestFileListError(t *testing.T) {
	if _, err := handleFileList(newEnv(), raw(t, proto.FileListParams{Path: filepath.Join(t.TempDir(), "nope")})); err == nil {
		t.Error("expected error for missing dir")
	}
}

// --- file.read ---------------------------------------------------------------

func TestFileReadOffsetLimitEOF(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	mustWrite(t, path, "0123456789")

	// offset+limit slice, not EOF
	res, err := handleFileRead(newEnv(), raw(t, proto.FileReadParams{Path: path, Offset: 2, Limit: 3}))
	if err != nil {
		t.Fatal(err)
	}
	fc := res.(*proto.FileContent)
	if string(fc.Data) != "234" {
		t.Errorf("data = %q, want 234", fc.Data)
	}
	if fc.Size != 10 {
		t.Errorf("size = %d, want 10", fc.Size)
	}
	if fc.EOF {
		t.Error("EOF should be false mid-file")
	}

	// read to end -> EOF
	res, _ = handleFileRead(newEnv(), raw(t, proto.FileReadParams{Path: path, Offset: 8, Limit: 100}))
	fc = res.(*proto.FileContent)
	if string(fc.Data) != "89" || !fc.EOF {
		t.Errorf("tail read data=%q eof=%v", fc.Data, fc.EOF)
	}

	// offset past end
	res, _ = handleFileRead(newEnv(), raw(t, proto.FileReadParams{Path: path, Offset: 100}))
	fc = res.(*proto.FileContent)
	if len(fc.Data) != 0 || !fc.EOF {
		t.Errorf("past end data=%q eof=%v", fc.Data, fc.EOF)
	}
}

func TestFileReadBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.WriteFile(bin, []byte{0x00, 0x01, 0x02, 'a'}, 0o644); err != nil {
		t.Fatal(err)
	}
	res, _ := handleFileRead(newEnv(), raw(t, proto.FileReadParams{Path: bin}))
	if !res.(*proto.FileContent).Binary {
		t.Error("expected binary=true for NUL content")
	}

	txt := filepath.Join(dir, "txt")
	mustWrite(t, txt, "hello 世界\nok\n")
	res, _ = handleFileRead(newEnv(), raw(t, proto.FileReadParams{Path: txt}))
	if res.(*proto.FileContent).Binary {
		t.Error("expected binary=false for utf-8 text")
	}
}

func TestFileReadCapTruncatesViaEOF(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big")
	data := make([]byte, maxReadCap+1000)
	for i := range data {
		data[i] = 'x'
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// limit beyond the hard cap: capped, and EOF=false signals more to read.
	res, _ := handleFileRead(newEnv(), raw(t, proto.FileReadParams{Path: path, Limit: 1 << 30}))
	fc := res.(*proto.FileContent)
	if len(fc.Data) != maxReadCap {
		t.Errorf("len(data) = %d, want %d", len(fc.Data), maxReadCap)
	}
	if fc.EOF {
		t.Error("EOF should be false when capped before end")
	}
}

// --- file.write --------------------------------------------------------------

func TestFileWriteAndBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "f.txt")

	// first write creates parent dirs, no backup made (file absent)
	res, err := handleFileWrite(newEnv(), raw(t, proto.FileWriteParams{Path: path, Data: []byte("v1"), Mode: "0600", Backup: true}))
	if err != nil {
		t.Fatal(err)
	}
	wr := res.(*proto.FileWriteResult)
	if wr.Backup != "" {
		t.Errorf("unexpected backup on first write: %q", wr.Backup)
	}
	if wr.Size != 2 {
		t.Errorf("size = %d, want 2", wr.Size)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}

	// second write with backup -> .bak holds old content
	res, err = handleFileWrite(newEnv(), raw(t, proto.FileWriteParams{Path: path, Data: []byte("v2"), Backup: true}))
	if err != nil {
		t.Fatal(err)
	}
	wr = res.(*proto.FileWriteResult)
	if wr.Backup != path+".bak" {
		t.Errorf("backup = %q, want %q", wr.Backup, path+".bak")
	}
	if b, _ := os.ReadFile(path + ".bak"); string(b) != "v1" {
		t.Errorf("backup content = %q, want v1", b)
	}
	if b, _ := os.ReadFile(path); string(b) != "v2" {
		t.Errorf("content = %q, want v2", b)
	}
}

func TestFileWriteBadMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if _, err := handleFileWrite(newEnv(), raw(t, proto.FileWriteParams{Path: path, Data: []byte("x"), Mode: "xyz"})); err == nil {
		t.Error("expected error for bad mode")
	}
}

// --- file.mkdir --------------------------------------------------------------

func TestFileMkdir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "c")
	if _, err := handleFileMkdir(newEnv(), raw(t, proto.FilePathParams{Path: path})); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		t.Errorf("mkdir did not create dir: %v", err)
	}
}

// --- file.delete -------------------------------------------------------------

func TestFileDeleteRecursiveProtection(t *testing.T) {
	dir := t.TempDir()
	nonEmpty := filepath.Join(dir, "d")
	if err := os.MkdirAll(filepath.Join(nonEmpty, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	// non-recursive on non-empty dir -> error, dir stays
	if _, err := handleFileDelete(newEnv(), raw(t, proto.FileDeleteParams{Path: nonEmpty})); err == nil {
		t.Error("expected error deleting non-empty dir without recursive")
	}
	if _, err := os.Stat(nonEmpty); err != nil {
		t.Error("dir should still exist")
	}
	// recursive -> gone
	if _, err := handleFileDelete(newEnv(), raw(t, proto.FileDeleteParams{Path: nonEmpty, Recursive: true})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(nonEmpty); !os.IsNotExist(err) {
		t.Error("dir should be removed")
	}

	// single file
	f := filepath.Join(dir, "f")
	mustWrite(t, f, "x")
	if _, err := handleFileDelete(newEnv(), raw(t, proto.FileDeleteParams{Path: f})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Error("file should be removed")
	}
}

func TestFileDeleteRefusals(t *testing.T) {
	if _, err := handleFileDelete(newEnv(), raw(t, proto.FileDeleteParams{Path: "/"})); err == nil {
		t.Error("expected refusal for root")
	}
	if _, err := handleFileDelete(newEnv(), raw(t, proto.FileDeleteParams{Path: "   "})); err == nil {
		t.Error("expected refusal for empty path")
	}
	// missing path -> error
	if _, err := handleFileDelete(newEnv(), raw(t, proto.FileDeleteParams{Path: filepath.Join(t.TempDir(), "nope")})); err == nil {
		t.Error("expected error for missing path")
	}
}

// --- file.move ---------------------------------------------------------------

func TestFileMove(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "a")
	to := filepath.Join(dir, "b")
	mustWrite(t, from, "hi")
	if _, err := handleFileMove(newEnv(), raw(t, proto.FileMoveParams{From: from, To: to})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(from); !os.IsNotExist(err) {
		t.Error("source should be gone")
	}
	if b, _ := os.ReadFile(to); string(b) != "hi" {
		t.Errorf("dest content = %q, want hi", b)
	}
}

// --- helpers -----------------------------------------------------------------

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", msg)
}
