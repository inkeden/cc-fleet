package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
)

// Android has no /etc/resolv.conf, so Go's resolver would ask localhost and
// every lookup would fail. Use Termux's file plus public servers instead.
func init() {
	prefix := os.Getenv("PREFIX")
	if prefix == "" {
		prefix = "/data/data/com.termux/files/usr"
	}
	conf, _ := os.ReadFile(filepath.Join(prefix, "etc", "resolv.conf"))
	servers := dnsServers(string(conf))
	var cur atomic.Uint32 // stays on a server that works, moves on when one fails
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			i := cur.Load()
			next := func() { cur.CompareAndSwap(i, i+1) }
			var d net.Dialer
			c, err := d.DialContext(ctx, network, servers[int(i)%len(servers)])
			if err != nil {
				next()
				return nil, err
			}
			if u, ok := c.(*net.UDPConn); ok {
				return &dnsConn{UDPConn: u, failed: next}, nil
			}
			return c, nil
		},
	}
}

// dnsConn reports a server that does not answer. It embeds *net.UDPConn so the
// resolver still recognises a packet connection.
type dnsConn struct {
	*net.UDPConn
	failed func()
}

func (c *dnsConn) Read(b []byte) (int, error) {
	n, err := c.UDPConn.Read(b)
	if err != nil {
		c.failed()
	}
	return n, err
}
