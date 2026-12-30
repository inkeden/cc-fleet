package main

import (
	"bufio"
	"net/netip"
	"strings"
)

// fallbackDNS is tried after the servers of resolv.conf. One of them is
// reachable from practically any network (223.5.5.5 from mainland China).
var fallbackDNS = []string{"223.5.5.5", "1.1.1.1", "8.8.8.8"}

// dnsServers returns the "ip:53" list to query, given resolv.conf content.
func dnsServers(resolvConf string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		ip, err := netip.ParseAddr(s)
		if err != nil || seen[ip.String()] {
			return
		}
		seen[ip.String()] = true
		out = append(out, netip.AddrPortFrom(ip, 53).String())
	}
	sc := bufio.NewScanner(strings.NewReader(resolvConf))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) >= 2 && f[0] == "nameserver" {
			add(f[1])
		}
	}
	for _, s := range fallbackDNS {
		add(s)
	}
	return out
}
