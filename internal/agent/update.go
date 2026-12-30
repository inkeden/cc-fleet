package agent

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"
)

// UpdatePublicKey is the base64-encoded Ed25519 public key the agent uses to
// verify a ReleaseManifest's signature before self-updating. A release build
// overrides it with -ldflags "-X ccfleet/internal/agent.UpdatePublicKey=<b64>".
// Empty means auto-update is disabled (an unsigned/unverifiable release is
// never applied). The compiled-in default is the public half of the release
// key kept out of the repository (see scripts/build-dist.sh); the private key
// signs the manifest at build/release time only.
var UpdatePublicKey = "ORl7IsPs3gFJTzgcurghwG98lijtv33NyddarwY8fow="

// updateThrottle is the minimum time between update attempts for the same
// target version: a repeated TypeUpdate notice for a version that already
// failed is ignored until the window elapses, so a bad release cannot spin the
// agent in a download/verify loop.
const updateThrottle = 10 * time.Minute

// manifestDownloadLimit bounds the manifest body. A release manifest is a few
// hundred bytes; 1 MiB is a generous ceiling.
const manifestDownloadLimit = 1 << 20

// artifactDownloadLimit bounds a downloaded agent binary (256 MiB).
const artifactDownloadLimit = 256 << 20

// updateState holds per-agent auto-update state and injectable seams for tests.
// The zero value is ready to use; real implementations are filled in lazily so
// that production code needs no wiring in Agent.New.
type updateState struct {
	mu      sync.Mutex
	lastVer string    // last version we attempted (success exits the process)
	lastAt  time.Time // when we last attempted lastVer

	// Test seams. nil selects the real implementation.
	client  *http.Client           // nil => http.DefaultClient with a timeout
	exePath func() (string, error) // nil => os.Executable
	exit    func(code int)         // nil => os.Exit (abstracted so tests do not exit)
	now     func() time.Time       // nil => time.Now
	logf    func(string, ...any)   // nil => a.cfg.Logf
}

func (u *updateState) nowFn() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

func (u *updateState) httpClient() *http.Client {
	if u.client != nil {
		return u.client
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (u *updateState) executable() (string, error) {
	if u.exePath != nil {
		return u.exePath()
	}
	return os.Executable()
}

func (u *updateState) doExit(code int) {
	if u.exit != nil {
		u.exit(code)
		return
	}
	os.Exit(code)
}

// canonicalManifestBytes returns the bytes an Ed25519 signature covers: the
// JSON of the manifest with Sig forced to "". Both the agent (verify) and the
// signing tool (cmd/ccf-sign) compute this by re-marshaling a copy of the
// struct, so the on-disk formatting of manifest.json is irrelevant and the
// byte stream is reproducible (struct field order is fixed; encoding/json sorts
// map keys).
func canonicalManifestBytes(m proto.ReleaseManifest) ([]byte, error) {
	c := m
	c.Sig = ""
	return json.Marshal(c)
}

// handleUpdate is invoked (in its own goroutine) when the hub pushes a
// TypeUpdate notice. It fetches the signed manifest from notice.ManifestURL,
// verifies its Ed25519 signature with UpdatePublicKey, and — if the signed
// version differs from the running one — downloads this platform's artifact,
// verifies its SHA-256, atomically replaces the running executable and exits so
// the service manager restarts it on the new binary.
//
// Every failure (empty key, bad signature, missing artifact, sha mismatch,
// download/replace error) is logged and the agent keeps running on the current
// binary; an unverified binary is never applied.
func (a *Agent) handleUpdate(notice proto.UpdateNotice) {
	logf := a.upd.logf
	if logf == nil {
		logf = a.cfg.Logf
	}

	if UpdatePublicKey == "" {
		logf("agent: update notice %s ignored: auto-update disabled (no release public key compiled in)", notice.Version)
		return
	}

	// Throttle: skip a version we attempted recently. Record the attempt
	// up-front so repeated notices for a failing version are suppressed.
	a.upd.mu.Lock()
	if notice.Version == a.upd.lastVer && a.upd.nowFn().Sub(a.upd.lastAt) < updateThrottle {
		a.upd.mu.Unlock()
		logf("agent: update %s already attempted recently; skipping", notice.Version)
		return
	}
	a.upd.lastVer = notice.Version
	a.upd.lastAt = a.upd.nowFn()
	a.upd.mu.Unlock()

	if err := a.applyUpdate(notice, logf); err != nil {
		logf("agent: auto-update to %s failed: %v (continuing on %s)", notice.Version, err, Version)
	}
}

// applyUpdate performs the manifest fetch, verification, artifact download and
// atomic replace. It returns nil only after the running executable has been
// replaced and a.upd.doExit has been called (which does not return in
// production); any other outcome returns an error without touching the binary.
func (a *Agent) applyUpdate(notice proto.UpdateNotice, logf func(string, ...any)) error {
	pub, err := base64.StdEncoding.DecodeString(UpdatePublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid release public key")
	}

	origin, err := httpOrigin(a.url)
	if err != nil {
		return fmt.Errorf("derive hub origin: %w", err)
	}
	manifestURL, err := joinURL(origin, notice.ManifestURL)
	if err != nil {
		return fmt.Errorf("manifest url: %w", err)
	}

	manifest, err := a.fetchManifest(manifestURL)
	if err != nil {
		return err
	}

	// Verify the signature over the canonical (Sig="") JSON.
	if manifest.Sig == "" {
		return fmt.Errorf("manifest has no signature")
	}
	sig, err := base64.StdEncoding.DecodeString(manifest.Sig)
	if err != nil {
		return fmt.Errorf("decode signature: %w", err)
	}
	canonical, err := canonicalManifestBytes(manifest)
	if err != nil {
		return fmt.Errorf("canonicalize manifest: %w", err)
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), canonical, sig) {
		return fmt.Errorf("manifest signature does not verify")
	}

	if manifest.Version == Version {
		logf("agent: already on %s; no update needed", Version)
		return nil
	}

	key := runtime.GOOS + "/" + runtime.GOARCH
	art, ok := manifest.Artifacts[key]
	if !ok {
		return fmt.Errorf("manifest %s has no artifact for %s", manifest.Version, key)
	}
	if art.File == "" || art.SHA256 == "" {
		return fmt.Errorf("manifest artifact for %s is incomplete", key)
	}

	exe, err := a.upd.executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}

	artURL, err := joinURL(origin, "/dl/"+art.File)
	if err != nil {
		return fmt.Errorf("artifact url: %w", err)
	}

	tmp, err := a.downloadArtifact(artURL, exe, art.SHA256)
	if err != nil {
		return err
	}

	if err := replaceExecutable(tmp, exe); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace executable: %w", err)
	}

	logf("agent: updated %s -> %s; exiting for service manager restart", Version, manifest.Version)
	a.upd.doExit(0)
	return nil // reached only in tests where doExit is a stub
}

// fetchManifest downloads and decodes the ReleaseManifest at url.
func (a *Agent) fetchManifest(url string) (proto.ReleaseManifest, error) {
	var m proto.ReleaseManifest
	resp, err := a.upd.httpClient().Get(url)
	if err != nil {
		return m, fmt.Errorf("fetch manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return m, fmt.Errorf("fetch manifest: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, manifestDownloadLimit))
	if err != nil {
		return m, fmt.Errorf("read manifest: %w", err)
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return m, fmt.Errorf("parse manifest: %w", err)
	}
	return m, nil
}

// downloadArtifact downloads url into a temporary file in the same directory as
// exe (so the later rename stays on one filesystem), verifies its SHA-256
// against wantHex, chmods it 0755 and returns the temp path. On any error the
// temp file is removed and "" is returned.
func (a *Agent) downloadArtifact(url, exe, wantHex string) (string, error) {
	dir := filepath.Dir(exe)
	f, err := os.CreateTemp(dir, ".ccf-update-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmp := f.Name()
	cleanup := func(cause error) (string, error) {
		f.Close()
		_ = os.Remove(tmp)
		return "", cause
	}

	resp, err := a.upd.httpClient().Get(url)
	if err != nil {
		return cleanup(fmt.Errorf("fetch artifact: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cleanup(fmt.Errorf("fetch artifact: HTTP %d", resp.StatusCode))
	}

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, artifactDownloadLimit)); err != nil {
		return cleanup(fmt.Errorf("download artifact: %w", err))
	}
	if err := f.Chmod(0o755); err != nil {
		return cleanup(fmt.Errorf("chmod artifact: %w", err))
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("close artifact: %w", err)
	}

	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, wantHex) {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("artifact sha256 mismatch: got %s want %s", got, wantHex)
	}
	return tmp, nil
}

// httpOrigin turns the normalized hub WebSocket URL (ws://host/ws/agent or
// wss://...) into the matching http(s)://host origin.
func httpOrigin(wsURL string) (string, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "ws", "http":
		u.Scheme = "http"
	case "wss", "https":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("unexpected hub URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("hub URL %q has no host", wsURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

// joinURL resolves ref against origin. An absolute http(s) ref is used as-is; a
// path ref (e.g. "/dl/manifest.json") is joined onto the origin.
func joinURL(origin, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("empty reference")
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref, nil
	}
	base, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(rel).String(), nil
}
