package fwd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

// mockEnv is a minimal rpcm4.Env: only Context is exercised by fwd.http.
type mockEnv struct{ ctx context.Context }

func (m mockEnv) Context() context.Context                { return m.ctx }
func (m mockEnv) OpenStream(string) (rpcm4.Stream, error) { return nil, fmt.Errorf("no streams") }
func (m mockEnv) TriggerRefresh()                         {}

// portOf extracts the numeric port from an httptest server URL.
func portOf(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("port %q: %v", u.Port(), err)
	}
	return p
}

func call(t *testing.T, p proto.FwdHTTPParams) (*proto.FwdHTTPResult, error) {
	t.Helper()
	params, _ := json.Marshal(p)
	res, err := handleFwdHTTP(mockEnv{ctx: context.Background()}, params)
	if err != nil {
		return nil, err
	}
	fr, ok := res.(*proto.FwdHTTPResult)
	if !ok {
		t.Fatalf("result type %T", res)
	}
	return fr, nil
}

func TestFwdHTTPProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("X-Echo", string(b))
		}
		w.Header().Set("X-Custom", r.Header.Get("X-Custom"))
		w.Header().Set("X-Path", r.URL.RequestURI())
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("hello from backend"))
	}))
	defer srv.Close()
	port := portOf(t, srv.URL)

	res, err := call(t, proto.FwdHTTPParams{
		Port:   port,
		Method: http.MethodGet,
		Path:   "/foo/bar?x=1",
		Header: map[string][]string{"X-Custom": {"abc"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != http.StatusCreated {
		t.Fatalf("status %d", res.Status)
	}
	if string(res.Body) != "hello from backend" {
		t.Fatalf("body %q", res.Body)
	}
	if got := http.Header(res.Header).Get("X-Custom"); got != "abc" {
		t.Fatalf("forwarded header X-Custom=%q", got)
	}
	if got := http.Header(res.Header).Get("X-Path"); got != "/foo/bar?x=1" {
		t.Fatalf("path/query not forwarded: %q", got)
	}
}

func TestFwdHTTPPostBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(append([]byte("echo:"), b...))
	}))
	defer srv.Close()
	res, err := call(t, proto.FwdHTTPParams{
		Port:   portOf(t, srv.URL),
		Method: http.MethodPost,
		Path:   "/",
		Body:   []byte("payload"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Body) != "echo:payload" {
		t.Fatalf("body %q", res.Body)
	}
}

func TestFwdHTTPBodyTruncation(t *testing.T) {
	big := strings.Repeat("A", maxFwdBody+5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, big)
	}))
	defer srv.Close()
	res, err := call(t, proto.FwdHTTPParams{Port: portOf(t, srv.URL), Method: http.MethodGet, Path: "/"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Body) != maxFwdBody {
		t.Fatalf("body truncated to %d, want %d", len(res.Body), maxFwdBody)
	}
}

func TestFwdHTTPInvalidPort(t *testing.T) {
	for _, port := range []int{0, -1, 70000} {
		params, _ := json.Marshal(proto.FwdHTTPParams{Port: port, Method: "GET", Path: "/"})
		if _, err := handleFwdHTTP(mockEnv{ctx: context.Background()}, params); err == nil {
			t.Fatalf("port %d: expected error", port)
		}
	}
}

func TestFwdHTTPConnRefused(t *testing.T) {
	// A closed httptest server frees its port; dialing it should error (502 at
	// the hub), not panic.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	port := portOf(t, srv.URL)
	srv.Close()
	if _, err := call(t, proto.FwdHTTPParams{Port: port, Method: "GET", Path: "/"}); err == nil {
		t.Fatal("expected dial error")
	}
}
