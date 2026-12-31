package main

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"

	"github.com/showmethebots/chuck/internal/egress"
)

// sharedSpace is 100.64.0.0/10: carrier NAT and Tailscale. netip does not
// count it as private.
var sharedSpace = netip.MustParsePrefix("100.64.0.0/10")

// allowAddr is the egress proxy's address check (#68). On top of what
// egress.DefaultAllowAddr refuses it refuses private ranges, 100.64/10 and
// every address on the Machine's own interfaces, so a run cannot reach
// the Machine's root namespace, the gateway or another Machine through
// the proxy, whatever name resolves there. chuck lists the exceptions
// (chuckAddrs). ifaces is net.InterfaceAddrs; it is read at every check,
// and an address is refused when it cannot be read.
func allowAddr(chuck []netip.Addr, ifaces func() ([]net.Addr, error)) func(netip.Addr) bool {
	return func(a netip.Addr) bool {
		if !egress.DefaultAllowAddr(a) {
			return false
		}
		a = plainAddr(a)
		if slices.Contains(chuck, a) {
			return true
		}
		if a.IsPrivate() || sharedSpace.Contains(a) {
			return false
		}
		own, err := ifaces()
		if err != nil {
			return false
		}
		return !slices.ContainsFunc(own, func(n net.Addr) bool {
			p, err := netip.ParsePrefix(n.String())
			return err != nil || plainAddr(p.Addr()) == a
		})
	}
}

// plainAddr drops an IPv4-in-IPv6 form and a zone, so that one address
// compares equal however it is written.
func plainAddr(a netip.Addr) netip.Addr { return a.Unmap().WithZone("") }

// chuckAddrs is the exception to allowAddr: the addresses rawURL's host is
// or resolves to now that allowAddr would refuse, so that a chuck on a
// private address (local development) still answers its workers. It is
// empty for a chuck on public addresses, and when the name does not
// resolve. Addresses egress.DefaultAllowAddr refuses, loopback among
// them, are never an exception.
func chuckAddrs(ctx context.Context, rawURL string, lookup func(ctx context.Context, network, host string) ([]netip.Addr, error), ifaces func() ([]net.Addr, error)) []netip.Addr {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(u.Hostname()); err == nil {
		addrs = []netip.Addr{a}
	} else if addrs, err = lookup(ctx, "ip", u.Hostname()); err != nil {
		return nil
	}
	allowed := allowAddr(nil, ifaces)
	var out []netip.Addr
	for _, a := range addrs {
		if egress.DefaultAllowAddr(a) && !allowed(a) && !slices.Contains(out, plainAddr(a)) {
			out = append(out, plainAddr(a))
		}
	}
	return out
}
