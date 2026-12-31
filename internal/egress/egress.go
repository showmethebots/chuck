// Package egress is the worker's allowlist proxy (#62). A worker's
// validate.setup and claude run in a network namespace whose only way out
// is this proxy, which serves HTTP CONNECT (and plain absolute-URI HTTP)
// to the hosts on the run's allowlist and refuses everything else. It
// resolves every name itself, so the namespace needs no resolver and DNS
// tunnelling has nowhere to go. It never intercepts TLS: it matches the
// host name the client asked for, not what flows inside the tunnel.
//
// What it does not close: anything sent to a host that is on the list, and
// a listed name whose DNS an attacker controls (resolved addresses are
// still checked by Proxy.AllowAddr).
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

// Allowlist matches host names and ports. An entry is a host name
// ("api.github.com"), a wildcard covering subdomains only ("*.github.com"
// matches "codeload.github.com" but not "github.com"), or either with a
// port ("dev.example.com:3000"). An entry without a port allows 80 and
// 443. A listed name still cannot reach a loopback or link-local address
// unless Proxy.AllowAddr allows it.
type Allowlist struct {
	entries []entry
}

type entry struct {
	host     string // lowercased, no trailing dot; for wildcards, ".github.com"
	wildcard bool
	port     int // 0: 80 and 443
}

// ParseAllowlist parses entries, reporting every bad one at once.
func ParseAllowlist(entries []string) (*Allowlist, error) {
	var a Allowlist
	var errs []error
	for _, raw := range entries {
		e, err := parseEntry(raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		a.entries = append(a.entries, e)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &a, nil
}

func parseEntry(raw string) (entry, error) {
	s := strings.TrimSpace(raw)
	var e entry
	if h, p, err := net.SplitHostPort(s); err == nil {
		port, perr := strconv.Atoi(p)
		if perr != nil || port < 1 || port > 65535 {
			return e, fmt.Errorf("egress entry %q: bad port", raw)
		}
		s, e.port = h, port
	} else if len(s) > 2 && s[0] == '[' && s[len(s)-1] == ']' {
		s = s[1 : len(s)-1] // a bracketed IPv6 address with no port
	}
	if strings.HasPrefix(s, "*.") {
		e.wildcard = true
		s = s[1:] // keep the leading dot
	}
	s = normalize(s)
	name := strings.TrimPrefix(s, ".")
	if name == "" || strings.ContainsAny(name, "*/@ []") || strings.Contains(name, "..") {
		return e, fmt.Errorf("egress entry %q: not a host name", raw)
	}
	if e.wildcard && !strings.Contains(name, ".") {
		return e, fmt.Errorf("egress entry %q: a wildcard needs at least two labels", raw)
	}
	if _, err := netip.ParseAddr(name); err == nil && e.wildcard {
		return e, fmt.Errorf("egress entry %q: an IP address cannot be a wildcard", raw)
	}
	e.host = s
	return e, nil
}

func normalize(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// Allows reports whether host:port is on the list.
func (a *Allowlist) Allows(host string, port int) bool {
	if a == nil {
		return false
	}
	h := normalize(host)
	if h == "" {
		return false
	}
	for _, e := range a.entries {
		if e.port == 0 && port != 80 && port != 443 {
			continue
		}
		if e.port != 0 && e.port != port {
			continue
		}
		if e.wildcard {
			// A wildcard never reaches past a public suffix: "*.amazonaws.com"
			// must not cover "anyone.s3.amazonaws.com", whose suffix
			// "s3.amazonaws.com" is longer than the wildcard's base.
			if strings.HasSuffix(h, e.host) && len(h) > len(e.host) && belowSuffix(h, e.host) {
				return true
			}
			continue
		}
		if h == e.host {
			return true
		}
	}
	return false
}

// Event is one request the proxy decided on. Refused events go to the
// run's evidence so a flaky validate shows what it was denied.
type Event struct {
	Time    time.Time `json:"time"`
	Method  string    `json:"method"`
	Host    string    `json:"host"`
	Port    int       `json:"port"`
	Allowed bool      `json:"allowed"`
	// Reason is set when a request was refused, or would have been in
	// report-only mode.
	Reason string `json:"reason,omitempty"`
}

// Proxy is an http.Handler serving CONNECT and absolute-URI HTTP requests
// to allowlisted hosts.
type Proxy struct {
	List *Allowlist
	// ReportOnly lets refused requests through, still logging them, so a
	// repo's real hosts can be collected before its list is enforced.
	ReportOnly bool
	// Log receives every decision. It must be safe for concurrent use.
	Log func(Event)
	// AllowAddr decides whether a resolved address may be dialled. Nil
	// means DefaultAllowAddr.
	AllowAddr func(netip.Addr) bool
	// Resolver resolves host names. Nil means net.DefaultResolver.
	Resolver interface {
		LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	}
	// DialTimeout bounds each dial. Zero means 15 seconds.
	DialTimeout time.Duration

	once      sync.Once
	transport *http.Transport
}

// DefaultAllowAddr refuses loopback, unspecified, link-local (which
// includes the cloud metadata address 169.254.169.254) and multicast
// addresses, so a listed name that resolves to one cannot reach the
// Machine's loopback services or the metadata address. It allows
// private ranges (10/8, 172.16/12, 192.168/16, fc00::/7, which holds
// Fly's fdaa::/16); a caller that knows its private destinations should
// pass a tighter AllowAddr, as chuck-worker does.
func DefaultAllowAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsValid() && !a.IsLoopback() && !a.IsUnspecified() &&
		!a.IsLinkLocalUnicast() && !a.IsLinkLocalMulticast() &&
		!a.IsInterfaceLocalMulticast() && !a.IsMulticast()
}

// errNoAddr is dial's error when AllowAddr accepts none of a host's
// addresses.
var errNoAddr = errors.New("no permitted address")

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	p.serveForward(w, r)
}

// check decides on host:port and logs it. It returns the reason for a
// refusal, or "" when the request may go ahead.
func (p *Proxy) check(method, host string, port int) string {
	reason := ""
	if !p.List.Allows(host, port) {
		reason = "not on the allowlist"
	}
	allowed := reason == "" || p.ReportOnly
	p.log(method, host, port, allowed, reason)
	if allowed {
		return ""
	}
	return reason
}

func (p *Proxy) log(method, host string, port int, allowed bool, reason string) {
	if p.Log != nil {
		p.Log(Event{Time: time.Now().UTC(), Method: method, Host: normalize(host), Port: port, Allowed: allowed, Reason: reason})
	}
}

// logDialErr logs a request check let through that dial then refused by
// address, in report-only mode too. It is an event of its own, after
// check's: a request is logged before its name is resolved, so that one
// that never finishes is still on record.
func (p *Proxy) logDialErr(method, host string, port int, err error) {
	if errors.Is(err, errNoAddr) {
		p.log(method, host, port, false, errNoAddr.Error())
	}
}

func splitTarget(hostport string, defPort int) (string, int, error) {
	host, ps, err := net.SplitHostPort(hostport)
	if err != nil {
		var addrErr *net.AddrError
		if errors.As(err, &addrErr) && addrErr.Err == "missing port in address" && defPort != 0 {
			return hostport, defPort, nil
		}
		return "", 0, err
	}
	port, err := strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("bad port %q", ps)
	}
	return host, port, nil
}

func (p *Proxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := splitTarget(r.Host, 0)
	if err != nil || host == "" {
		http.Error(w, "egress: CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	if reason := p.check(r.Method, host, port); reason != "" {
		http.Error(w, "egress: "+host+": "+reason, http.StatusForbidden)
		return
	}
	upstream, err := p.dial(r.Context(), host, port)
	if err != nil {
		p.logDialErr(r.Method, host, port, err)
		http.Error(w, "egress: "+host+": "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "egress: cannot tunnel", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	// Bytes the client sent after the CONNECT line may already be buffered.
	if n := buf.Reader.Buffered(); n > 0 {
		pending, _ := buf.Peek(n)
		if _, err := upstream.Write(pending); err != nil {
			_ = client.Close()
			_ = upstream.Close()
			return
		}
	}
	pipe(client, upstream)
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
	_ = a.Close()
	_ = b.Close()
}

// hopHeaders are removed from forwarded requests and responses.
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func (p *Proxy) serveForward(w http.ResponseWriter, r *http.Request) {
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		// https:// goes through CONNECT; anything else is not a proxy request.
		http.Error(w, "egress: only CONNECT and absolute http:// requests", http.StatusBadRequest)
		return
	}
	host, port, err := splitTarget(r.URL.Host, 80)
	if err != nil || host == "" {
		http.Error(w, "egress: bad host", http.StatusBadRequest)
		return
	}
	if reason := p.check(r.Method, host, port); reason != "" {
		http.Error(w, "egress: "+host+": "+reason, http.StatusForbidden)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := p.roundTripper().RoundTrip(out)
	if err != nil {
		p.logDialErr(r.Method, host, port, err)
		http.Error(w, "egress: "+host+": "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) roundTripper() http.RoundTripper {
	p.once.Do(func() {
		p.transport = &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				host, port, err := splitTarget(addr, 0)
				if err != nil {
					return nil, err
				}
				return p.dial(ctx, host, port)
			},
			MaxIdleConns:          16,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
		}
	})
	return p.transport
}

// dial resolves host itself and connects to the first address AllowAddr
// accepts. Redirects in forwarded requests are not followed (the client
// sees them and comes back through the proxy), so every host is checked.
func (p *Proxy) dial(ctx context.Context, host string, port int) (net.Conn, error) {
	allow := p.AllowAddr
	if allow == nil {
		allow = DefaultAllowAddr
	}
	timeout := p.DialTimeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		var res interface {
			LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
		} = net.DefaultResolver
		if p.Resolver != nil {
			res = p.Resolver
		}
		addrs, err = res.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("lookup failed")
		}
	}
	var d net.Dialer
	lastErr := error(fmt.Errorf("refused: %w", errNoAddr))
	for _, a := range addrs {
		if !allow(a) {
			continue
		}
		c, err := d.DialContext(ctx, "tcp", netip.AddrPortFrom(a.Unmap(), uint16(port)).String())
		if err == nil {
			return c, nil
		}
		lastErr = fmt.Errorf("connect failed: %w", err)
	}
	return nil, lastErr
}

// belowSuffix reports whether base (".example.com") sits below host's
// public suffix, private section included, so that every host the wildcard
// covers has one owner. An IP address has no suffix and never matches a
// wildcard.
func belowSuffix(host, base string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	suffix, _ := publicsuffix.PublicSuffix(host)
	return len(suffix) < len(base)-1
}
