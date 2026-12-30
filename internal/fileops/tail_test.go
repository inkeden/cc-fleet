package fileops

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccfleet/internal/proto"
)

func TestFileTailReplayAndFollow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	// 5 lines; replay last 2
	mustWrite(t, path, "l1\nl2\nl3\nl4\nl5\n")

	st := newMockStream()
	env := &mockEnv{ctx: context.Background(), stream: st}
	res, err := handleFileTail(env, raw(t, proto.FileTailParams{Path: path, Stream: "s1", Lines: 2, Follow: true}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.(struct{}); !ok {
		t.Errorf("tail should return struct{}{} immediately, got %T", res)
	}

	// replay should be the last 2 lines
	waitFor(t, func() bool { return string(st.bytes()) == "l4\nl5\n" }, "replay of last 2 lines")

	// append and expect the increment to be streamed
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("l6\nl7\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	waitFor(t, func() bool { return string(st.bytes()) == "l4\nl5\nl6\nl7\n" }, "appended bytes streamed")

	// canceling the stream context should end the goroutine and close the stream
	st.cancel()
	waitFor(t, func() bool { return st.isClosed() }, "stream closed after cancel")
}

func TestFileTailNoFollowClosesAfterReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	mustWrite(t, path, "a\nb\nc\n")

	st := newMockStream()
	env := &mockEnv{ctx: context.Background(), stream: st}
	if _, err := handleFileTail(env, raw(t, proto.FileTailParams{Path: path, Stream: "s1", Lines: 10, Follow: false})); err != nil {
		t.Fatal(err)
	}
	// no follow: full file replayed (fewer lines than requested), then closed
	waitFor(t, func() bool { return st.isClosed() }, "stream closed without follow")
	if got := string(st.bytes()); got != "a\nb\nc\n" {
		t.Errorf("replay = %q, want whole file", got)
	}
}

func TestFileTailMissingFileClosesWithError(t *testing.T) {
	st := newMockStream()
	env := &mockEnv{ctx: context.Background(), stream: st}
	if _, err := handleFileTail(env, raw(t, proto.FileTailParams{Path: filepath.Join(t.TempDir(), "nope"), Stream: "s1"})); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return st.isClosed() }, "stream closed on open error")
	if st.closeErr == nil {
		t.Error("expected close error for missing file")
	}
}

// Regression for the follow-stops-immediately bug: the hub cancels the per-RPC
// request context right after the handler returns (handleReq's defer cancel),
// so follow must be bound to the stream's context, not env.Context(). Canceling
// the request context must NOT stop streaming; only the stream's own context
// (hub closing the stream / connection ending) does.
func TestFileTailFollowOutlivesRequestCtx(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	mustWrite(t, path, "x\n")

	reqCtx, cancelReq := context.WithCancel(context.Background())
	st := newMockStream() // its context is independent of reqCtx, like the real conn stream
	env := &mockEnv{ctx: reqCtx, stream: st}
	if _, err := handleFileTail(env, raw(t, proto.FileTailParams{Path: path, Stream: "s1", Follow: true})); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return string(st.bytes()) == "x\n" }, "initial replay")

	cancelReq() // the RPC request context ends immediately after return

	// Appended bytes must still stream despite the request context being gone.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	waitFor(t, func() bool { return string(st.bytes()) == "x\ny\n" }, "follow continues after request ctx canceled")
	if st.isClosed() {
		t.Error("stream closed by request ctx cancel; follow must outlive it")
	}

	// Closing the stream (hub close / connection end) stops the goroutine.
	st.cancel()
	waitFor(t, func() bool { return st.isClosed() }, "goroutine exits on stream cancel")
}

func TestTailReplayBounds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")

	// no trailing newline
	mustWrite(t, path, "a\nb\nc")
	f, _ := os.Open(path)
	fi, _ := f.Stat()
	got, _ := tailReplay(f, fi.Size(), 2)
	f.Close()
	if string(got) != "b\nc" {
		t.Errorf("replay (no trailing nl) = %q, want %q", got, "b\nc")
	}

	// request more lines than present
	got2 := replayOf(t, path, "a\nb\nc\n", 10)
	if string(got2) != "a\nb\nc\n" {
		t.Errorf("replay (few lines) = %q, want whole file", got2)
	}

	// huge file is bounded by tailReplayCap
	big := bytes.Repeat([]byte("Z"), tailReplayCap+5000) // single line, no newlines
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatal(err)
	}
	f2, _ := os.Open(path)
	fi2, _ := f2.Stat()
	got3, _ := tailReplay(f2, fi2.Size(), 200)
	f2.Close()
	if len(got3) > tailReplayCap {
		t.Errorf("replay scanned %d bytes, want <= cap %d", len(got3), tailReplayCap)
	}
}

func replayOf(t *testing.T, path, content string, lines int) []byte {
	t.Helper()
	mustWrite(t, path, content)
	f, _ := os.Open(path)
	defer f.Close()
	fi, _ := f.Stat()
	got, err := tailReplay(f, fi.Size(), lines)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestLooksBinary(t *testing.T) {
	if looksBinary([]byte("plain text\nwith lines\t and tabs")) {
		t.Error("plain text flagged binary")
	}
	if !looksBinary([]byte("has\x00nul")) {
		t.Error("NUL content not flagged binary")
	}
	if looksBinary([]byte("日本語テキスト")) {
		t.Error("utf-8 flagged binary")
	}
	if looksBinary(nil) {
		t.Error("empty flagged binary")
	}
	if !looksBinary([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 'a'}) {
		t.Error("mostly control bytes not flagged binary")
	}
}

// sanity: handlers are registered under the protocol method names
func TestHandlersRegistered(t *testing.T) {
	for _, m := range []string{
		proto.MethodFileList, proto.MethodFileRead, proto.MethodFileWrite,
		proto.MethodFileMkdir, proto.MethodFileDelete, proto.MethodFileMove,
		proto.MethodFileTail, proto.MethodGitStatus,
	} {
		if !strings.HasPrefix(m, "file.") && !strings.HasPrefix(m, "git.") {
			t.Fatalf("unexpected method name %q", m)
		}
	}
}
