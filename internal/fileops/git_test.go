package fileops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"ccfleet/internal/proto"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

func TestGitStatusNotARepo(t *testing.T) {
	res, err := handleGitStatus(newEnv(), raw(t, proto.FilePathParams{Path: t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	if res.(*proto.GitStatus).Repo {
		t.Error("expected repo=false for a non-repo dir")
	}
}

func TestGitStatusRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "test@example.com")
	git(t, dir, "config", "user.name", "Tester")
	git(t, dir, "config", "commit.gpgsign", "false")

	mustWrite(t, filepath.Join(dir, "committed.txt"), "hello\n")
	git(t, dir, "add", "committed.txt")
	git(t, dir, "commit", "-q", "-m", "initial commit")

	// one modified tracked file, one untracked file
	mustWrite(t, filepath.Join(dir, "committed.txt"), "hello world\n")
	mustWrite(t, filepath.Join(dir, "new.txt"), "fresh\n")

	// query from a subpath to confirm toplevel detection
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := handleGitStatus(newEnv(), raw(t, proto.FilePathParams{Path: sub}))
	if err != nil {
		t.Fatal(err)
	}
	st := res.(*proto.GitStatus)
	if !st.Repo {
		t.Fatal("expected repo=true")
	}
	root, _ := filepath.EvalSymlinks(dir)
	gotRoot, _ := filepath.EvalSymlinks(st.Root)
	if gotRoot != root {
		t.Errorf("root = %q, want %q", st.Root, dir)
	}
	if st.Branch == "" {
		t.Error("branch should be set")
	}
	if st.LastCommit == nil {
		t.Fatal("last commit missing")
	}
	if st.LastCommit.Subject != "initial commit" {
		t.Errorf("subject = %q, want %q", st.LastCommit.Subject, "initial commit")
	}
	if st.LastCommit.Author != "Tester" {
		t.Errorf("author = %q, want Tester", st.LastCommit.Author)
	}
	if len(st.LastCommit.Hash) != 40 {
		t.Errorf("hash = %q, want 40 chars", st.LastCommit.Hash)
	}
	if st.LastCommit.Time == 0 {
		t.Error("commit time not parsed")
	}

	files := map[string]string{}
	for _, f := range st.Files {
		files[f.Path] = f.XY
	}
	if xy, ok := files["committed.txt"]; !ok || xy != " M" {
		t.Errorf("committed.txt xy = %q (present=%v), want \" M\"", xy, ok)
	}
	if xy, ok := files["new.txt"]; !ok || xy != "??" {
		t.Errorf("new.txt xy = %q (present=%v), want \"??\"", xy, ok)
	}
}

func TestParsePorcelainV2AheadBehind(t *testing.T) {
	out := strings.Join([]string{
		"# branch.oid abc123",
		"# branch.head main",
		"# branch.upstream origin/main",
		"# branch.ab +3 -2",
		"1 .M N... 100644 100644 100644 h1 h2 file1.go",
		"1 A. N... 000000 100644 100644 h3 h4 added.go",
		"? untracked.txt",
		"! ignored.log",
	}, "\n")
	var st proto.GitStatus
	parsePorcelainV2(&st, out)
	if st.Branch != "main" || st.Upstream != "origin/main" {
		t.Errorf("branch/upstream = %q/%q", st.Branch, st.Upstream)
	}
	if st.Ahead != 3 || st.Behind != 2 {
		t.Errorf("ahead/behind = %d/%d, want 3/2", st.Ahead, st.Behind)
	}
	want := map[string]string{"file1.go": " M", "added.go": "A ", "untracked.txt": "??"}
	if len(st.Files) != len(want) {
		t.Fatalf("files = %+v, want %v entries", st.Files, len(want))
	}
	for _, f := range st.Files {
		if want[f.Path] != f.XY {
			t.Errorf("%s xy = %q, want %q", f.Path, f.XY, want[f.Path])
		}
	}
}

// ensure the git helper honors a canceled context quickly
func TestGitOutputContextCanceled(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gitOutput(ctx, t.TempDir(), "status"); err == nil {
		t.Error("expected error with canceled context")
	}
}
