package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// machineAddrs stands in for a Machine's interfaces: Fly's private pair,
// and a public address.
func machineAddrs() ([]net.Addr, error) {
	var out []net.Addr
	for _, s := range []string{"127.0.0.1/8", "172.19.4.2/29", "fdaa:1:2:a7b::2/112", "203.0.113.9/24", "2001:db8::9/64"} {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, err
		}
		out = append(out, &net.IPNet{IP: ip, Mask: n.Mask})
	}
	return out, nil
}

func addrs(t *testing.T, s ...string) []netip.Addr {
	t.Helper()
	var out []netip.Addr
	for _, a := range s {
		out = append(out, netip.MustParseAddr(a))
	}
	return out
}

func TestAllowAddr(t *testing.T) {
	allow := allowAddr(addrs(t, "10.0.0.7", "100.64.0.7"), machineAddrs)
	for addr, want := range map[string]bool{
		"140.82.112.3": true, "2606:4700::1": true, "100.63.255.255": true, "100.128.0.0": true,
		"172.15.0.1": true, "172.32.0.1": true,
		// Private ranges and 100.64/10, however they are written.
		"10.0.0.1": false, "172.16.0.1": false, "192.168.0.1": false, "fdaa::2": false, "fc00::1": false,
		"100.64.0.1": false, "100.127.255.255": false, "::ffff:10.0.0.1": false, "::ffff:100.64.0.1": false,
		"fdaa::2%eth0": false,
		// The Machine's own addresses, the public ones included; another
		// address on the same subnet is not the Machine's.
		"172.19.4.2": false, "203.0.113.9": false, "::ffff:203.0.113.9": false, "2001:db8::9": false,
		"2001:db8::9%eth0": false, "203.0.113.10": true, "2001:db8::a": true,
		// What egress.DefaultAllowAddr refuses stays refused.
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "169.254.169.254": false, "fe80::1": false,
		// chuck's own addresses, and only those.
		"10.0.0.7": true, "::ffff:10.0.0.7": true, "100.64.0.7": true, "10.0.0.8": false,
	} {
		if got := allow(netip.MustParseAddr(addr)); got != want {
			t.Errorf("allow(%s) = %v, want %v", addr, got, want)
		}
	}
	if allow(netip.Addr{}) {
		t.Error("allowed the zero address")
	}
}

// TestAllowAddrWithoutInterfaces checks that an interface list that cannot
// be read refuses every address but chuck's.
func TestAllowAddrWithoutInterfaces(t *testing.T) {
	allow := allowAddr(addrs(t, "10.0.0.7"), func() ([]net.Addr, error) { return nil, errors.New("no netlink") })
	if allow(netip.MustParseAddr("140.82.112.3")) {
		t.Error("allowed an address without knowing the Machine's own")
	}
	if !allow(netip.MustParseAddr("10.0.0.7")) {
		t.Error("refused chuck")
	}
}

func TestChuckAddrs(t *testing.T) {
	names := map[string][]netip.Addr{
		"chuck.example.com": addrs(t, "140.82.112.3", "2606:4700::1"),
		"chuck.internal":    addrs(t, "10.0.0.7", "::ffff:10.0.0.7", "fdaa::7"),
		"mixed.example.com": addrs(t, "140.82.112.3", "10.0.0.7"),
		"localhost":         addrs(t, "127.0.0.1", "::1"),
	}
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if a, ok := names[host]; ok && network == "ip" {
			return a, nil
		}
		return nil, errors.New("no such host")
	}
	for url, want := range map[string]string{
		// Public: no exception.
		"https://chuck.example.com": "", "https://140.82.112.3": "",
		// Private, by name and as an address.
		"http://chuck.internal:8080": "10.0.0.7 fdaa::7", "http://10.0.0.7:8080": "10.0.0.7",
		"http://[fdaa::7]:8080": "fdaa::7", "http://100.64.0.7": "100.64.0.7",
		"https://mixed.example.com": "10.0.0.7",
		// The Machine's own address: chuck and the worker on one laptop.
		"http://172.19.4.2:8080": "172.19.4.2", "http://203.0.113.9": "203.0.113.9",
		// Loopback is never an exception; nor is what does not resolve.
		"http://localhost:8080": "", "http://127.0.0.1:8080": "", "http://169.254.169.254": "",
		"http://gone.example.com": "", "": "", "://": "",
	} {
		var got []string
		for _, a := range chuckAddrs(context.Background(), url, lookup, machineAddrs) {
			got = append(got, a.String())
		}
		slices.Sort(got)
		if s := strings.Join(got, " "); s != want {
			t.Errorf("chuckAddrs(%q) = %q, want %q", url, s, want)
		}
	}
}
