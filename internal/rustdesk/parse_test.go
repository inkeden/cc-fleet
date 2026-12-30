package rustdesk

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestParseRustDeskID(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single quotes",
			in: `rendezvous_server = 'relay.example.com'
id = '123456789'
password = ''
enc_id = 'ABCDEF'
`,
			want: "123456789",
		},
		{
			name: "double quotes with options section",
			in: `id = "0987654321"

[options]
relay-server = "relay.example.com"
key = "abc123="
`,
			want: "0987654321",
		},
		{
			name: "spaces and comments",
			in:   "# cfg\n   id   =   '555000111'   \n",
			want: "555000111",
		},
		{
			name: "no id key",
			in:   "enc_id = 'nope'\nrelay-server = 'r'\n",
			want: "",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "id inside bracketed section header is ignored",
			in:   "[id]\nkey = 'v'\n",
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseRustDeskID(c.in); got != c.want {
				t.Errorf("parseRustDeskID(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestExtractID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"123456789\n", "123456789"},
		{"[info] starting\n987654321\n", "987654321"},
		{"  445566778  ", "445566778"},
		{"no id here", ""},
		{"", ""},
		{"12ab34", ""},
	}
	for _, c := range cases {
		if got := extractID(c.in); got != c.want {
			t.Errorf("extractID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIsDigits(t *testing.T) {
	for in, want := range map[string]bool{"123": true, "": false, "12a": false, "0": true, " 1": false} {
		if got := isDigits(in); got != want {
			t.Errorf("isDigits(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestDetectNotInstalled: with an empty HOME (and APPDATA) and no `rustdesk` on
// PATH, detect reports Installed=false without error and sets a note.
func TestDetectNotInstalled(t *testing.T) {
	if _, err := exec.LookPath("rustdesk"); err == nil {
		t.Skip("rustdesk is installed on this host; skipping not-installed case")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("APPDATA", filepath.Join(dir, "AppData")) // no RustDesk under it

	info := detect(context.Background())
	if info.Installed {
		t.Fatalf("Installed = true, want false (info=%+v)", info)
	}
	if info.ID != "" {
		t.Errorf("ID = %q, want empty", info.ID)
	}
	if info.Note == "" {
		t.Error("Note should explain that RustDesk was not detected")
	}
}

// TestDetectFromConfig: a RustDesk2.toml placed at the platform config path is
// discovered (id + Installed) when the CLI is absent.
func TestDetectFromConfig(t *testing.T) {
	if _, err := exec.LookPath("rustdesk"); err == nil {
		t.Skip("rustdesk is installed on this host; CLI would take precedence")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)

	var cfg string
	switch runtime.GOOS {
	case "windows":
		appData := filepath.Join(dir, "AppData", "Roaming")
		t.Setenv("APPDATA", appData)
		cfg = filepath.Join(appData, "RustDesk", "config", "RustDesk2.toml")
	case "darwin":
		cfg = filepath.Join(dir, "Library", "Preferences", "com.carriez.RustDesk", "RustDesk2.toml")
	default:
		cfg = filepath.Join(dir, ".config", "rustdesk", "RustDesk2.toml")
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("id = '246813579'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	info := detect(context.Background())
	if !info.Installed {
		t.Errorf("Installed = false, want true (info=%+v)", info)
	}
	if info.ID != "246813579" {
		t.Errorf("ID = %q, want 246813579", info.ID)
	}
	if info.Note != "" {
		t.Errorf("Note = %q, want empty when id resolved", info.Note)
	}
}
