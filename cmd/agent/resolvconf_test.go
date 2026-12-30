package main

import (
	"slices"
	"testing"
)

func TestDNSServers(t *testing.T) {
	for _, c := range []struct {
		conf string
		want []string
	}{
		{"", []string{"223.5.5.5:53", "1.1.1.1:53", "8.8.8.8:53"}},
		{"# c\nnameserver 8.8.8.8\nnameserver\t8.8.4.4 # x\nnameserver junk\noptions a\n",
			[]string{"8.8.8.8:53", "8.8.4.4:53", "223.5.5.5:53", "1.1.1.1:53"}},
		{"nameserver 2001:4860:4860::8888", []string{"[2001:4860:4860::8888]:53", "223.5.5.5:53", "1.1.1.1:53", "8.8.8.8:53"}},
	} {
		if got := dnsServers(c.conf); !slices.Equal(got, c.want) {
			t.Errorf("dnsServers(%q) = %v, want %v", c.conf, got, c.want)
		}
	}
}
