package fileops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

func handleGitStatus(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FilePathParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	abs, err := cleanAbs(p.Path)
	if err != nil {
		return nil, err
	}
	ctx := env.Context()
	// Not a work tree -> repo=false, no error.
	rootOut, err := gitOutput(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return &proto.GitStatus{Repo: false}, nil
	}
	root := strings.TrimSpace(rootOut)
	st := &proto.GitStatus{Repo: true, Root: root}

	statusOut, err := gitOutput(ctx, root, "status", "--porcelain=v2", "--branch")
	if err != nil {
		return nil, err
	}
	parsePorcelainV2(st, statusOut)

	if logOut, err := gitOutput(ctx, root, "log", "-1", "--format=%H%x00%s%x00%an%x00%ct"); err == nil {
		rec := strings.TrimRight(logOut, "\n")
		parts := strings.Split(rec, "\x00")
		if len(parts) == 4 {
			t, _ := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
			st.LastCommit = &proto.GitCommit{
				Hash:    parts[0],
				Subject: parts[1],
				Author:  parts[2],
				Time:    t,
			}
		}
	}
	return st, nil
}

// gitOutput runs `git -C dir args...` and returns stdout.
func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// parsePorcelainV2 fills branch/upstream/ahead/behind and changed files from
// `git status --porcelain=v2 --branch` output. The v2 "unmodified" marker '.'
// is normalized to a space so XY matches the conventional two-letter codes
// (" M", "A ", "??", ...).
func parsePorcelainV2(st *proto.GitStatus, out string) {
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			st.Branch = strings.TrimPrefix(line, "# branch.head ")
		case strings.HasPrefix(line, "# branch.upstream "):
			st.Upstream = strings.TrimPrefix(line, "# branch.upstream ")
		case strings.HasPrefix(line, "# branch.ab "):
			for _, f := range strings.Fields(strings.TrimPrefix(line, "# branch.ab ")) {
				n, err := strconv.Atoi(f[1:])
				if err != nil {
					continue
				}
				switch f[0] {
				case '+':
					st.Ahead = n
				case '-':
					st.Behind = n
				}
			}
		case strings.HasPrefix(line, "# "):
			// other header (branch.oid, etc.); ignore
		case strings.HasPrefix(line, "1 "):
			// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>
			parts := strings.SplitN(line, " ", 9)
			if len(parts) == 9 {
				st.Files = append(st.Files, proto.GitFile{XY: normalizeXY(parts[1]), Path: parts[8]})
			}
		case strings.HasPrefix(line, "2 "):
			// 2 <XY> ... <Xscore> <path><TAB><origPath>
			parts := strings.SplitN(line, " ", 10)
			if len(parts) == 10 {
				path := parts[9]
				if i := strings.IndexByte(path, '\t'); i >= 0 {
					path = path[:i]
				}
				st.Files = append(st.Files, proto.GitFile{XY: normalizeXY(parts[1]), Path: path})
			}
		case strings.HasPrefix(line, "u "):
			// u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
			parts := strings.SplitN(line, " ", 11)
			if len(parts) == 11 {
				st.Files = append(st.Files, proto.GitFile{XY: normalizeXY(parts[1]), Path: parts[10]})
			}
		case strings.HasPrefix(line, "? "):
			st.Files = append(st.Files, proto.GitFile{XY: "??", Path: strings.TrimPrefix(line, "? ")})
		case strings.HasPrefix(line, "! "):
			// ignored file; skip
		}
	}
}

func normalizeXY(xy string) string {
	return strings.ReplaceAll(xy, ".", " ")
}
