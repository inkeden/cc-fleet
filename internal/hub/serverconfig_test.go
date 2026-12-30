package hub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

func TestParseHubURL(t *testing.T) {
	for _, c := range []struct {
		in, want string
		port     int
	}{
		{"https://fleet.example.com", "https://fleet.example.com", 443},
		{"https://fleet.example.com:443/", "https://fleet.example.com", 443},
		{"HTTPS://203.0.113.10:8443", "https://203.0.113.10:8443", 8443},
		{" http://192.168.1.10:8787/ ", "http://192.168.1.10:8787", 8787},
		{"http://nas", "http://nas", 80},
		{"https://[2001:db8::1]:8443", "https://[2001:db8::1]:8443", 8443},
		{"https://[2001:db8::1]", "https://[2001:db8::1]", 443},
	} {
		got, port, err := ParseHubURL(c.in)
		if err != nil || got != c.want || port != c.port {
			t.Errorf("ParseHubURL(%q) = %q, %d, %v; want %q, %d", c.in, got, port, err, c.want, c.port)
		}
	}
	for _, in := range []string{
		"", "fleet.example.com", "192.168.1.10:8787", "ftp://x", "https://", "https://u:p@x", "https://x/path",
		"https://x?q=1", "https://x#f", "https://x:0", "https://x:70000", "https://x;id", "https://$(id)",
		"https://x'y", "https://x`id`", "https://0.0.0.0", "https://[fe80::1%25eth0]", "https://-x",
	} {
		if got, _, err := ParseHubURL(in); err == nil {
			t.Errorf("ParseHubURL(%q) = %q, want an error", in, got)
		}
	}
}

func writeTestCert(t *testing.T, st *Store, dns string, ip net.IP) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{dns}, IPAddresses: []net.IP{ip}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	cert, key := st.TLSPaths()
	if err := os.MkdirAll(filepath.Dir(cert), 0o700); err != nil {
		t.Fatal(err)
	}
	for p, b := range map[string]*pem.Block{cert: {Type: "CERTIFICATE", Bytes: der}, key: {Type: "PRIVATE KEY", Bytes: kb}} {
		if err := os.WriteFile(p, pem.EncodeToMemory(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServerConfigFile(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c, err := st.LoadServerConfig(); c != nil || err != nil {
		t.Fatalf("missing file: %v, %v", c, err)
	}
	if _, err := st.SaveServerURL("http://192.168.1.10:8787/"); err != nil {
		t.Fatal(err)
	}
	if c, err := st.LoadServerConfig(); err != nil || c.URL != "http://192.168.1.10:8787" {
		t.Fatalf("load: %v, %v", c, err)
	}
	// https without a certificate is refused and leaves the file alone.
	if _, err := st.SaveServerURL("https://fleet.example.com"); err == nil {
		t.Fatal("https without a certificate accepted")
	}
	writeTestCert(t, st, "fleet.example.com", net.ParseIP("203.0.113.10"))
	for _, u := range []string{"https://fleet.example.com", "https://203.0.113.10:8443"} {
		if _, err := st.SaveServerURL(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	if _, err := st.SaveServerURL("https://other.example.com"); err == nil {
		t.Error("certificate for another host accepted")
	}
	for _, body := range []string{`{`, `{}`, `{"ulr":"http://x"}`, `{"url":"x"}`, `{"url":"http://x"} junk`} {
		if err := os.WriteFile(st.ServerConfigPath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := st.LoadServerConfig(); err == nil {
			t.Errorf("%s accepted", body)
		}
	}
}

func TestMeReportsHubURL(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.PublicURL = "https://fleet.example.com" })
	if me := decode[proto.MeResp](t, e.get(e.login(), "/api/me")); me.HubURL != "https://fleet.example.com" {
		t.Errorf("hub_url = %q", me.HubURL)
	}
}
