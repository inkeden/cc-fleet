// Command ccf-sign builds and/or signs a cc-fleet release manifest
// (proto.ReleaseManifest) with an Ed25519 private key.
//
// Generate a manifest from the built artifacts in a dist directory, signing it
// in the same run when a key is given:
//
//	ccf-sign -gen -dir dist -version "$(git describe)" -key release.key -out dist/manifest.json
//
// Sign an existing manifest in place:
//
//	ccf-sign -key release.key -in dist/manifest.json -out dist/manifest.json
//
// The signature covers the canonical JSON of the manifest with its "sig" field
// set to "" (encoding/json of the struct copy; struct order is fixed and map
// keys are sorted, so the byte stream is reproducible). The agent re-computes
// the same bytes to verify, so manifest.json may be pretty-printed on disk.
//
// The private key file is base64 of a 64-byte Ed25519 private key (as written
// by scripts/build-dist.sh and kept out of the repository). Without -key the
// manifest is written unsigned and a warning is printed: the agent refuses an
// unsigned/unverifiable manifest, so this is a safe fallback, never a release.
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"ccfleet/internal/proto"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ccf-sign:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		gen     bool
		dir     string
		version string
		keyPath string
		in      string
		out     string
	)
	fs := flag.NewFlagSet("ccf-sign", flag.ContinueOnError)
	fs.BoolVar(&gen, "gen", false, "generate the manifest by scanning -dir for cc-fleet-agent-* binaries")
	fs.StringVar(&dir, "dir", "", "dist directory (with -gen)")
	fs.StringVar(&version, "version", "", "release version string (with -gen)")
	fs.StringVar(&keyPath, "key", "", "Ed25519 private key file (base64 of 64 bytes); omit to write unsigned")
	fs.StringVar(&in, "in", "", "input manifest.json to sign (without -gen)")
	fs.StringVar(&out, "out", "", "output manifest.json (default: -dir/manifest.json or -in)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}

	var manifest proto.ReleaseManifest
	var err error
	if gen {
		if dir == "" || version == "" {
			return fmt.Errorf("-gen requires -dir and -version")
		}
		manifest, err = generate(dir, version)
		if err != nil {
			return err
		}
		if out == "" {
			out = filepath.Join(dir, "manifest.json")
		}
	} else {
		if in == "" {
			return fmt.Errorf("-in is required (or use -gen)")
		}
		manifest, err = readManifest(in)
		if err != nil {
			return err
		}
		if out == "" {
			out = in
		}
	}

	if keyPath != "" {
		if err := sign(&manifest, keyPath); err != nil {
			return err
		}
	} else {
		manifest.Sig = ""
		fmt.Fprintln(os.Stderr, "ccf-sign: WARNING no -key given; writing an UNSIGNED manifest (agents will refuse to auto-update from it)")
	}

	return writeManifest(out, manifest)
}

// generate scans dir for cc-fleet-agent-<os>-<arch>[.exe] binaries and builds a
// manifest keyed by "<os>/<arch>".
func generate(dir, version string) (proto.ReleaseManifest, error) {
	m := proto.ReleaseManifest{Version: version, Artifacts: map[string]proto.ReleaseArtifact{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m, fmt.Errorf("read dist dir: %w", err)
	}
	const prefix = "cc-fleet-agent-"
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := strings.TrimPrefix(name, prefix)
		rest = strings.TrimSuffix(rest, ".exe")
		parts := strings.Split(rest, "-")
		if len(parts) != 2 {
			continue // not an <os>-<arch> agent artifact
		}
		sum, err := sha256File(filepath.Join(dir, name))
		if err != nil {
			return m, err
		}
		m.Artifacts[parts[0]+"/"+parts[1]] = proto.ReleaseArtifact{File: name, SHA256: sum}
	}
	if len(m.Artifacts) == 0 {
		return m, fmt.Errorf("no cc-fleet-agent-* artifacts found in %s", dir)
	}
	return m, nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readManifest(path string) (proto.ReleaseManifest, error) {
	var m proto.ReleaseManifest
	b, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("parse %s: %w", path, err)
	}
	return m, nil
}

// sign fills m.Sig with base64(Ed25519) over the canonical (Sig="") JSON.
func sign(m *proto.ReleaseManifest, keyPath string) error {
	key, err := loadPrivateKey(keyPath)
	if err != nil {
		return err
	}
	canonical, err := canonicalBytes(*m)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(key, canonical)
	m.Sig = base64.StdEncoding.EncodeToString(sig)
	return nil
}

// canonicalBytes returns the signed bytes: the manifest JSON with Sig forced to
// "". Must match internal/agent.canonicalManifestBytes.
func canonicalBytes(m proto.ReleaseManifest) ([]byte, error) {
	c := m
	c.Sig = ""
	return json.Marshal(c)
}

func loadPrivateKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("decode private key: %w", err)
	}
	switch len(raw) {
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	default:
		return nil, fmt.Errorf("private key is %d bytes, want %d or %d", len(raw), ed25519.SeedSize, ed25519.PrivateKeySize)
	}
}

func writeManifest(path string, m proto.ReleaseManifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}
