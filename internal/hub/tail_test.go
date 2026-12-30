package hub

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

func dialTail(e *env, c *http.Client, query, origin string) (*websocket.Conn, *http.Response, error) {
	d := websocket.Dialer{Jar: c.Jar, HandshakeTimeout: 3 * time.Second}
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	return d.Dial(e.wsURL("/ws/tail?"+query), hdr)
}

// TestTailRelay: the agent replays stream_data frames and the hub forwards them
// to the browser as binary frames; a browser disconnect sends stream_close.
func TestTailRelay(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()

	streamID := make(chan string, 1)
	var a *fakeAgent
	a = startAgent(e, e.token, nil, func(m proto.Msg) *proto.Msg {
		if m.Method != proto.MethodFileTail {
			return &proto.Msg{OK: false, Error: "unexpected method"}
		}
		var p proto.FileTailParams
		_ = json.Unmarshal(m.Params, &p)
		streamID <- p.Stream
		// The hub registers the stream before calling, so these are routed.
		a.send(proto.Msg{Type: proto.TypeStreamData, Stream: p.Stream, Bytes: []byte("line1\n")})
		a.send(proto.Msg{Type: proto.TypeStreamData, Stream: p.Stream, Bytes: []byte("line2\n")})
		return &proto.Msg{OK: true, Data: json.RawMessage(`{}`)}
	})
	e.waitOnline(c, "m1", true)

	ws, _, err := dialTail(e, c, "machine=m1&path=/var/log/app.log&lines=2&follow=1", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	id := <-streamID
	if id == "" {
		t.Fatal("empty stream id")
	}
	for _, want := range []string{"line1\n", "line2\n"} {
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		typ, data, err := ws.ReadMessage()
		if err != nil || typ != websocket.BinaryMessage || string(data) != want {
			t.Fatalf("browser got %d %q %v, want %q", typ, data, err, want)
		}
	}
	// Browser disconnects -> agent must receive a stream_close for this id.
	_ = ws.Close()
	sc := a.next(proto.TypeStreamClose)
	if sc.Stream != id {
		t.Fatalf("stream_close stream=%q, want %q", sc.Stream, id)
	}
}

// TestTailAgentCloses: the agent ending the stream closes the browser.
func TestTailAgentCloses(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	var a *fakeAgent
	a = startAgent(e, e.token, nil, func(m proto.Msg) *proto.Msg {
		if m.Method != proto.MethodFileTail {
			return &proto.Msg{OK: false}
		}
		var p proto.FileTailParams
		_ = json.Unmarshal(m.Params, &p)
		a.send(proto.Msg{Type: proto.TypeStreamData, Stream: p.Stream, Bytes: []byte("x")})
		a.send(proto.Msg{Type: proto.TypeStreamClose, Stream: p.Stream, Error: "file gone"})
		return &proto.Msg{OK: true, Data: json.RawMessage(`{}`)}
	})
	e.waitOnline(c, "m1", true)

	ws, _, err := dialTail(e, c, "machine=m1&path=/tmp/x", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, data, err := ws.ReadMessage(); err != nil || string(data) != "x" {
		t.Fatalf("data frame: %q %v", data, err)
	}
	if ctl := readExit(t, ws); ctl.Error != "file gone" {
		t.Fatalf("exit: %+v", ctl)
	}
}

// TestTailOwnerIsolation: a non-admin naming another owner is told "unknown
// machine" and the request never reaches that owner's agent.
func TestTailOwnerIsolation(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login() // alice
	startAgent(e, e.tokenB, nil, func(m proto.Msg) *proto.Msg {
		if m.Method == proto.MethodFileTail {
			t.Error("agent must not receive a cross-owner tail")
		}
		return nil
	})
	cb := e.loginAs(testUserB, testPasswordB)
	e.waitOnline(cb, "m1", true)

	ws, _, err := dialTail(e, c, "machine=m1&owner=bob&path=/tmp/x", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if ctl := readExit(t, ws); ctl.Error != "unknown machine" {
		t.Fatalf("exit: %+v", ctl)
	}
}

func TestTailMissingParams(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	if _, resp, err := dialTail(e, c, "machine=m1", e.srv.URL); err == nil || resp == nil || resp.StatusCode != 400 {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("missing path: err=%v status=%d", err, code)
	}
}
