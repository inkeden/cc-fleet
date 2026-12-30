package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// signManifest signs m the way cmd/ccf-sign does: Ed25519 over the canonical
// (Sig="") bytes. Exercises the agent's own canonicalization.
func signManifest(t *testing.T, m *proto.ReleaseManifest, key ed25519.PrivateKey) {
	t.Helper()
	b, err := canonicalManifestBytes(*m)
	if err != nil {
		t.Fatal(err)
	}
	m.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, b))
}

func genKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// setPubKey installs b64 as the compiled-in release public key for the test.
func setPubKey(t *testing.T, pub ed25519.PublicKey) {
	t.Helper()
	old := UpdatePublicKey
	UpdatePublicKey = base64.StdEncoding.EncodeToString(pub)
	t.Cleanup(func() { UpdatePublicKey = old })
}

func TestCanonicalManifestRoundTrip(t *testing.T) {
	pub, priv := genKey(t)
	m := proto.ReleaseManifest{
		Version: "v2",
		Artifacts: map[string]proto.ReleaseArtifact{
			"linux/amd64":  {File: "a", SHA256: "aa"},
			"darwin/arm64": {File: "b", SHA256: "bb"},
		},
	}
	signManifest(t, &m, priv)

	// Canonical bytes must ignore Sig and be reproducible regardless of Sig.
	b1, _ := canonicalManifestBytes(m)
	m2 := m
	m2.Sig = "tampered"
	b2, _ := canonicalManifestBytes(m2)
	if string(b1) != string(b2) {
		t.Fatalf("canonical bytes depend on Sig: %q vs %q", b1, b2)
	}
	sig, _ := base64.StdEncoding.DecodeString(m.Sig)
	if !ed25519.Verify(pub, b1, sig) {
		t.Fatal("signature does not verify over canonical bytes")
	}
	// A changed field must break verification.
	m.Version = "v3"
	b3, _ := canonicalManifestBytes(m)
	if ed25519.Verify(pub, b3, sig) {
		t.Fatal("signature verified after tampering with version")
	}
}

// updateServer serves a signed manifest and the artifact bytes at /dl/.
func updateServer(t *testing.T, m proto.ReleaseManifest, files map[string][]byte) *httptest.Server {
	t.Helper()
	mb, _ := json.Marshal(m)
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/manifest.json", func(w http.ResponseWriter, r *http.Request) { w.Write(mb) })
	for name, data := range files {
		d := data
		mux.HandleFunc("/dl/"+name, func(w http.ResponseWriter, r *http.Request) { w.Write(d) })
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newUpdAgent builds an Agent pointed at srv with update seams wired: a fake
// current executable at exePath and an exit stub recording the code.
func newUpdAgent(t *testing.T, srv *httptest.Server, exePath string, exited *int) *Agent {
	t.Helper()
	a, err := New(Config{HubURL: srv.URL, Token: "tok", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	a.upd.exePath = func() (string, error) { return exePath, nil }
	a.upd.exit = func(code int) { *exited = code }
	a.upd.logf = t.Logf
	return a
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestHandleUpdateReplacesBinary(t *testing.T) {
	pub, priv := genKey(t)
	setPubKey(t, pub)

	key := runtime.GOOS + "/" + runtime.GOARCH
	file := "cc-fleet-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	newBin := []byte("NEW-BINARY-" + runtime.GOOS)
	m := proto.ReleaseManifest{
		Version:   "9.9.9",
		Artifacts: map[string]proto.ReleaseArtifact{key: {File: file, SHA256: sha256hex(newBin)}},
	}
	signManifest(t, &m, priv)
	srv := updateServer(t, m, map[string][]byte{file: newBin})

	exePath := filepath.Join(t.TempDir(), "cc-fleet-agent")
	if err := os.WriteFile(exePath, []byte("OLD-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	exited := -1
	a := newUpdAgent(t, srv, exePath, &exited)

	a.handleUpdate(proto.UpdateNotice{Version: "9.9.9", ManifestURL: "/dl/manifest.json"})

	got, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(newBin) {
		t.Fatalf("binary not replaced: got %q", got)
	}
	if exited != 0 {
		t.Fatalf("exit stub not called with 0 (got %d)", exited)
	}
	// No temp files left behind.
	entries, _ := os.ReadDir(filepath.Dir(exePath))
	for _, e := range entries {
		if e.Name() != "cc-fleet-agent" {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}
}

func TestHandleUpdateRejects(t *testing.T) {
	key := runtime.GOOS + "/" + runtime.GOARCH
	file := "cc-fleet-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	newBin := []byte("NEW")

	base := func() proto.ReleaseManifest {
		return proto.ReleaseManifest{
			Version:   "9.9.9",
			Artifacts: map[string]proto.ReleaseArtifact{key: {File: file, SHA256: sha256hex(newBin)}},
		}
	}

	cases := []struct {
		name    string
		pubGood bool // install the real signing public key vs a wrong one
		emptyPK bool // force UpdatePublicKey == ""
		mutate  func(*proto.ReleaseManifest)
		files   map[string][]byte
	}{
		{name: "empty public key", emptyPK: true},
		{name: "wrong public key", pubGood: false},
		{name: "bad sha256", pubGood: true, mutate: func(m *proto.ReleaseManifest) {
			a := m.Artifacts[key]
			a.SHA256 = sha256hex([]byte("different"))
			m.Artifacts[key] = a
		}},
		{name: "same version", pubGood: true, mutate: func(m *proto.ReleaseManifest) { m.Version = Version }},
		{name: "no artifact for platform", pubGood: true, mutate: func(m *proto.ReleaseManifest) {
			m.Artifacts = map[string]proto.ReleaseArtifact{"plan9/386": {File: "x", SHA256: "yy"}}
		}},
		{name: "unsigned manifest", pubGood: true, mutate: func(m *proto.ReleaseManifest) { m.Sig = "" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signPub, signPriv := genKey(t)
			if tc.emptyPK {
				old := UpdatePublicKey
				UpdatePublicKey = ""
				t.Cleanup(func() { UpdatePublicKey = old })
			} else if tc.pubGood {
				setPubKey(t, signPub)
			} else {
				wrongPub, _ := genKey(t)
				setPubKey(t, wrongPub)
			}

			m := base()
			signManifest(t, &m, signPriv) // sign before mutate so "same version" keeps a valid sig
			if tc.mutate != nil {
				tc.mutate(&m)
				// Re-sign only cases that legitimately change signed content and
				// still expect verification to pass (same version, bad sha, no
				// artifact). The signature covers canonical bytes, so mutating
				// version/artifacts invalidates it unless re-signed.
				switch tc.name {
				case "same version", "bad sha256", "no artifact for platform":
					signManifest(t, &m, signPriv)
				}
			}
			files := tc.files
			if files == nil {
				files = map[string][]byte{file: newBin}
			}
			srv := updateServer(t, m, files)

			exePath := filepath.Join(t.TempDir(), "cc-fleet-agent")
			os.WriteFile(exePath, []byte("OLD"), 0o755)
			exited := -1
			a := newUpdAgent(t, srv, exePath, &exited)

			a.handleUpdate(proto.UpdateNotice{Version: m.Version, ManifestURL: "/dl/manifest.json"})

			if exited != -1 {
				t.Fatalf("%s: process exited (code %d); update should have been rejected", tc.name, exited)
			}
			got, _ := os.ReadFile(exePath)
			if string(got) != "OLD" {
				t.Fatalf("%s: binary was replaced (%q); update should have been rejected", tc.name, got)
			}
		})
	}
}

func TestHandleUpdateThrottle(t *testing.T) {
	pub, priv := genKey(t)
	setPubKey(t, pub)
	// Manifest whose sha256 never matches, so the update always fails and the
	// throttle governs retries.
	key := runtime.GOOS + "/" + runtime.GOARCH
	file := "cc-fleet-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	m := proto.ReleaseManifest{
		Version:   "9.9.9",
		Artifacts: map[string]proto.ReleaseArtifact{key: {File: file, SHA256: sha256hex([]byte("mismatch"))}},
	}
	signManifest(t, &m, priv)

	hits := 0
	mb, _ := json.Marshal(m)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dl/manifest.json" {
			hits++
		}
		w.Write(mb)
	}))
	t.Cleanup(srv.Close)

	exePath := filepath.Join(t.TempDir(), "cc-fleet-agent")
	os.WriteFile(exePath, []byte("OLD"), 0o755)
	exited := -1
	a := newUpdAgent(t, srv, exePath, &exited)

	a.handleUpdate(proto.UpdateNotice{Version: "9.9.9", ManifestURL: "/dl/manifest.json"})
	a.handleUpdate(proto.UpdateNotice{Version: "9.9.9", ManifestURL: "/dl/manifest.json"})
	if hits != 1 {
		t.Fatalf("throttle: fetched manifest %d times, want 1 for the same failing version within the window", hits)
	}

	// A different version is attempted immediately (not throttled).
	a.handleUpdate(proto.UpdateNotice{Version: "9.9.10", ManifestURL: "/dl/manifest.json"})
	if hits != 2 {
		t.Fatalf("throttle: a new version should be attempted (hits=%d)", hits)
	}

	// Advancing the clock past the window lets a previously-failed version
	// retry. Point lastVer back at 9.9.10 by re-attempting it, then jump the
	// clock and confirm the retry fetches again.
	a.upd.now = func() time.Time { return time.Now().Add(2 * updateThrottle) }
	a.handleUpdate(proto.UpdateNotice{Version: "9.9.10", ManifestURL: "/dl/manifest.json"})
	if hits != 3 {
		t.Fatalf("throttle: same version should retry after the window (hits=%d)", hits)
	}
}
