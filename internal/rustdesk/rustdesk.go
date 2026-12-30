// Package rustdesk implements the agent-side M6 RustDesk discovery handler
// (rustdesk.info). It reports whether RustDesk is installed on the machine and
// its device id, so the web UI can offer a one-click rustdesk://<id> deep link
// to a self-hosted RustDesk relay.
//
// The handler is strictly read-only: it never writes or changes the user's
// RustDesk configuration. Discovery is best-effort per platform — it prefers
// the `rustdesk` CLI (--get-id / --version) and falls back to a simple line
// scan of the RustDesk2.toml config file. When RustDesk is present but the id
// cannot be read, Installed is still reported true with an explanatory Note.
//
// The package compiles on linux, darwin and windows with no build tags: it
// uses only os.UserHomeDir / os.Getenv and a runtime.GOOS switch, never a
// platform-specific syscall. The handler registers with rpcm4 so the agent can
// dispatch it without importing this package directly.
package rustdesk

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

func init() {
	rpcm4.Register(proto.MethodRustDeskInfo, handleInfo)
}

// cmdTimeout bounds each external `rustdesk` invocation so a wedged binary
// cannot stall the RPC.
const cmdTimeout = 5 * time.Second

// handleInfo detects RustDesk and reports its device id (rustdesk.info).
func handleInfo(env rpcm4.Env, _ json.RawMessage) (any, error) {
	return detect(env.Context()), nil
}

// detect gathers the RustDesk state. It is split from the handler so tests (and
// future callers) can drive it with a context directly.
func detect(ctx context.Context) *proto.RustDeskInfo {
	info := &proto.RustDeskInfo{}
	if runtime.GOOS == "android" { // Termux cannot see other apps
		info.Note = "Android 上无法检测 RustDesk；如已安装，请在 RustDesk App 里查看设备 ID。"
		return info
	}

	// Prefer the CLI: it reports the live id even when the config path differs.
	if bin, err := exec.LookPath("rustdesk"); err == nil {
		info.Installed = true
		if out, ok := runRustDesk(ctx, bin, "--get-id"); ok {
			if id := extractID(out); id != "" {
				info.ID = id
			}
		}
		if out, ok := runRustDesk(ctx, bin, "--version"); ok {
			if v := firstLine(out); v != "" {
				info.Version = v
			}
		}
	}

	// Fall back to the config file for the id (and to detect an install that is
	// not on PATH, e.g. a GUI-only install).
	if info.ID == "" {
		for _, p := range configPaths() {
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			info.Installed = true
			if id := parseRustDeskID(string(b)); id != "" {
				info.ID = id
				break
			}
		}
	}

	switch {
	case !info.Installed:
		info.Note = "本机未检测到 RustDesk"
	case info.ID == "":
		info.Note = "已安装但无法读取设备 id，请在本机 RustDesk 界面查看"
	}
	return info
}

// runRustDesk runs `rustdesk <arg>` under a bounded child of ctx and returns
// its stdout on success. ok is false when the command fails or times out, so
// the caller simply skips that source.
func runRustDesk(ctx context.Context, bin, arg string) (out string, ok bool) {
	cctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, arg)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return buf.String(), true
}

// configPaths returns the candidate RustDesk2.toml locations for this platform,
// most specific first. It uses the agent process's own HOME/APPDATA, so the id
// read belongs to the user the agent runs as.
func configPaths() []string {
	var paths []string
	switch runtime.GOOS {
	case "windows":
		if appData := os.Getenv("APPDATA"); appData != "" {
			paths = append(paths, filepath.Join(appData, "RustDesk", "config", "RustDesk2.toml"))
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			paths = append(paths, filepath.Join(home, "Library", "Preferences", "com.carriez.RustDesk", "RustDesk2.toml"))
		}
	default: // linux and other unix-likes
		if home, err := os.UserHomeDir(); err == nil {
			paths = append(paths, filepath.Join(home, ".config", "rustdesk", "RustDesk2.toml"))
		}
		// A service-managed agent often runs as root; include its config too.
		paths = appendUnique(paths, "/root/.config/rustdesk/RustDesk2.toml")
	}
	return paths
}

// appendUnique appends p to paths unless it is already present.
func appendUnique(paths []string, p string) []string {
	for _, existing := range paths {
		if existing == p {
			return paths
		}
	}
	return append(paths, strings.TrimSpace(p))
}
