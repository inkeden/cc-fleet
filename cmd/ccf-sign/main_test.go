package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestGenerateSignVerify builds a manifest from fake artifacts, signs it, and
// verifies the signature the way the agent does: Ed25519 over the canonical
// (Sig="") bytes. It also pins the canonical form to encoding/json of the
// struct with Sig forced to "", the exact convention internal/agent re-computes
// to verify, so signing and verification stay interoperable.
func TestGenerateSignVerify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key")
	if err := os.WriteFile(keyPath, []byte(base64.StdEncoding.EncodeToString(priv)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cc-fleet-agent-linux-amd64", "cc-fleet-agent-windows-arm64.exe", "install.sh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("bytes-of-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	m, err := generate(dir, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	// install.sh is not an agent artifact; the two agent binaries are.
	if len(m.Artifacts) != 2 {
		t.Fatalf("artifacts = %v, want 2 (linux/amd64, windows/arm64)", m.Artifacts)
	}
	if _, ok := m.Artifacts["windows/arm64"]; !ok {
		t.Fatalf("missing windows/arm64 artifact: %v", m.Artifacts)
	}
	if err := sign(&m, keyPath); err != nil {
		t.Fatal(err)
	}

	// Canonical bytes must equal json.Marshal of the struct with Sig="", the
	// convention the agent re-computes to verify.
	cb, _ := canonicalBytes(m)
	want := m
	want.Sig = ""
	wb, _ := json.Marshal(want)
	if string(cb) != string(wb) {
		t.Fatalf("canonical bytes != json.Marshal(Sig=\"\"):\n got=%s\n want=%s", cb, wb)
	}

	sig, err := base64.StdEncoding.DecodeString(m.Sig)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, cb, sig) {
		t.Fatal("signature does not verify")
	}
}
