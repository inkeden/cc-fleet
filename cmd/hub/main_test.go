package main

import (
	"testing"

	"ccfleet/internal/hub"
)

func TestResolveNetwork(t *testing.T) {
	st, err := hub.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cert, key := st.TLSPaths()
	def := network{listen: "127.0.0.1:8787"}
	lan := &hub.ServerConfig{URL: "http://192.168.1.10:8787"}
	pub := &hub.ServerConfig{URL: "https://fleet.example.com"}
	for name, c := range map[string]struct {
		sc       *hub.ServerConfig
		flags    network
		explicit bool
		want     network
	}{
		"no file":             {nil, def, false, def},
		"no file, with flags": {nil, network{":1", "c", "k"}, true, network{":1", "c", "k"}},
		"lan":                 {lan, def, false, network{listen: ":8787"}},
		"https":               {pub, def, false, network{":443", cert, key}},
		"--listen wins":       {pub, def, true, def},
		"--tls-cert wins":     {pub, network{def.listen, "c", "k"}, false, network{":443", "c", "k"}},
	} {
		got, err := resolveNetwork(st, c.sc, c.flags, c.explicit)
		if err != nil || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, c.want)
		}
	}
}
