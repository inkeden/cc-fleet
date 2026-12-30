// Package fwd implements the agent-side port-forward handler (fwd.http): it
// dials 127.0.0.1:<port> and performs one buffered HTTP request, returning the
// response. The hub calls this internally from its /fwd/<token>/ reverse proxy;
// it is not a UserMethod.
package fwd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

// maxFwdBody caps the response body buffered back to the hub (10 MiB). A larger
// body is truncated at this size.
const maxFwdBody = 10 << 20

func init() {
	rpcm4.Register(proto.MethodFwdHTTP, handleFwdHTTP)
}

func handleFwdHTTP(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.FwdHTTPParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.Port < 1 || p.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d", p.Port)
	}
	method := p.Method
	if method == "" {
		method = http.MethodGet
	}
	path := p.Path
	if path == "" {
		path = "/"
	} else if path[0] != '/' {
		path = "/" + path
	}
	// Only ever reach the local loopback interface.
	url := "http://127.0.0.1:" + strconv.Itoa(p.Port) + path

	var body io.Reader
	if len(p.Body) > 0 {
		body = bytes.NewReader(p.Body)
	}
	req, err := http.NewRequestWithContext(env.Context(), method, url, body)
	if err != nil {
		return nil, err
	}
	for k, vs := range p.Header {
		switch http.CanonicalHeaderKey(k) {
		case "Host":
			// Carried by req.Host / req.URL, not the header map; forwarding the
			// browser's Host would mislabel the local request.
			continue
		case "Accept-Encoding":
			// Drop it so net/http's transport advertises its own gzip and
			// transparently decompresses the response (it only does this when
			// the caller set no Accept-Encoding). Otherwise a compressing
			// backend returns a gzip body that the hub would relay as-is while
			// stripping Content-Encoding, giving the browser garbage.
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}

	client := &http.Client{
		Timeout: 30 * time.Second,
		// Return redirects to the caller instead of chasing them (which could
		// leave 127.0.0.1).
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxFwdBody))
	if err != nil {
		return nil, err
	}
	return &proto.FwdHTTPResult{Status: resp.StatusCode, Header: resp.Header, Body: buf}, nil
}
