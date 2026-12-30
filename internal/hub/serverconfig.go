package hub

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ServerConfig is <data>/server.json: the one setting an administrator edits.
// It is separate from config.json because that file is rewritten as a whole by
// the CLI and the web UI. Everything else is derived from URL.
type ServerConfig struct {
	URL string `json:"url"`
}

var hostnameRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// ParseHubURL validates the address users and agents open and returns it in
// canonical form, plus its port. Only scheme, host and port are allowed: the
// value is pasted into the shell commands shown by the web UI.
func ParseHubURL(s string) (canonical string, port int, err error) {
	bad := func(why string) (string, int, error) {
		return "", 0, fmt.Errorf("invalid url %q: %s (examples: https://fleet.example.com, http://192.168.1.10:8787)", s, why)
	}
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return bad("cannot be parsed")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http":
		port = 80
	case "https":
		port = 443
	default:
		return bad("it must start with http:// or https://")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return bad("only scheme, host and port are allowed")
	}
	host := u.Hostname()
	if ip, e := netip.ParseAddr(host); e == nil {
		if ip.Zone() != "" || ip.IsUnspecified() {
			return bad("the host must be an address other machines can open")
		}
	} else if !hostnameRE.MatchString(host) {
		return bad("bad host name")
	}
	hostport := host
	if strings.Contains(host, ":") {
		hostport = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return bad("bad port")
		}
		if n != port {
			hostport = net.JoinHostPort(host, strconv.Itoa(n))
		}
		port = n
	}
	return u.Scheme + "://" + hostport, port, nil
}

func (s *Store) ServerConfigPath() string { return filepath.Join(s.Dir, "server.json") }

// TLSPaths returns the fixed certificate and key locations used for https.
func (s *Store) TLSPaths() (cert, key string) {
	return filepath.Join(s.Dir, "tls", "cert.pem"), filepath.Join(s.Dir, "tls", "key.pem")
}

// LoadServerConfig reads server.json; it returns nil if there is none.
func (s *Store) LoadServerConfig() (*ServerConfig, error) {
	b, err := os.ReadFile(s.ServerConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // a typo must not be ignored silently
	var c ServerConfig
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.ServerConfigPath(), err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: unexpected data after the JSON object", s.ServerConfigPath())
	}
	if c.URL, _, err = ParseHubURL(c.URL); err != nil {
		return nil, fmt.Errorf("%s: %w", s.ServerConfigPath(), err)
	}
	return &c, nil
}

// SaveServerURL validates rawURL (and, for https, the certificate) and writes
// server.json. It returns the canonical URL.
func (s *Store) SaveServerURL(rawURL string) (string, error) {
	u, _, err := ParseHubURL(rawURL)
	if err != nil {
		return "", err
	}
	if err := s.CheckTLS(u); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(ServerConfig{URL: u}, "", "  ")
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(s.Dir, ".server-*.json") // created 0600
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return u, os.Rename(tmp.Name(), s.ServerConfigPath())
}

// CheckTLS verifies that an https hubURL has a usable certificate that covers
// its host; otherwise every agent would refuse to connect.
func (s *Store) CheckTLS(hubURL string) error {
	u, err := url.Parse(hubURL)
	if err != nil {
		return err
	}
	if u.Scheme != "https" {
		return nil
	}
	cert, key := s.TLSPaths()
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return fmt.Errorf("https needs a certificate at %s and its key at %s: %w", cert, key, err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("%s: %w", cert, err)
	}
	if err := leaf.VerifyHostname(u.Hostname()); err != nil {
		return fmt.Errorf("%s does not match the url: %w", cert, err)
	}
	return nil
}
