package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestAllowlistMatching(t *testing.T) {
	a, err := ParseAllowlist([]string{
		"api.github.com", "*.githubusercontent.com", "*.example.com", "Proxy.Golang.org.", "localhost:3000", "10.0.0.5",
		"[2001:db8::1]", "[2001:db8::2]:8443",
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		host string
		port int
		want bool
	}{
		{"api.github.com", 443, true},
		{"API.GITHUB.COM.", 443, true},
		{"api.github.com", 80, true},
		{"api.github.com", 22, false},
		{"github.com", 443, false},
		{"evilapi.github.com", 443, false},
		{"api.github.com.evil.com", 443, false},
		// githubusercontent.com is a public suffix, so its wildcard covers no one.
		{"objects.githubusercontent.com", 443, false},
		{"a.b.example.com", 443, true},
		{"cdn.example.com", 443, true},
		{"githubusercontent.com", 443, false},
		{"xgithubusercontent.com", 443, false},
		{"proxy.golang.org", 443, true},
		{"localhost", 3000, true},
		{"localhost", 443, false},
		{"10.0.0.5", 443, true},
		{"10.0.0.6", 443, false},
		{"2001:db8::1", 443, true},
		{"2001:db8::1", 8443, false},
		{"2001:db8::2", 8443, true},
		{"2001:db8::2", 443, false},
		{"", 443, false},
	}
	for _, c := range cases {
		if got := a.Allows(c.host, c.port); got != c.want {
			t.Errorf("Allows(%q, %d) = %v, want %v", c.host, c.port, got, c.want)
		}
	}
	var nilList *Allowlist
	if nilList.Allows("api.github.com", 443) {
		t.Error("a nil list allowed a host")
	}
}

func TestParseAllowlistReportsEveryBadEntry(t *testing.T) {
	_, err := ParseAllowlist([]string{"ok.example.com", "", "*.com", "a b", "x:0", "x:99999", "*.10.0.0.1", "https://x.com", "a..b"})
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{`""`, `"*.com"`, `"a b"`, `"x:0"`, `"x:99999"`, `"*.10.0.0.1"`, `"https://x.com"`, `"a..b"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "ok.example.com") {
		t.Errorf("error mentions a good entry: %v", err)
	}
}

func TestDefaultAllowAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "::": false,
		"169.254.169.254": false, "fe80::1": false, "224.0.0.1": false,
		"::ffff:127.0.0.1": false,
		// Private ranges stay allowed by default; see the doc comment.
		"140.82.112.3": true, "10.1.2.3": true, "fdaa::3": true, "2606:4700::1": true,
	} {
		if got := DefaultAllowAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("DefaultAllowAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

// fakeResolver maps every name to loopback, so tests reach httptest servers
// by name.
type fakeResolver map[string]string

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return []netip.Addr{netip.MustParseAddr(a)}, nil
	}
	return nil, errors.New("no such host")
}

type recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *recorder) log(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) all() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...)
}

// setup starts an upstream TLS server and a plain one, and a proxy whose
// list holds "allowed.test" on both ports.
func setup(t *testing.T, reportOnly bool) (proxyURL *url.URL, tlsPort, plainPort int, rec *recorder) {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "hello %s proxy-auth=%q", r.Host, r.Header.Get("Proxy-Authorization"))
	})
	tlsSrv := httptest.NewTLSServer(handler)
	t.Cleanup(tlsSrv.Close)
	plainSrv := httptest.NewServer(handler)
	t.Cleanup(plainSrv.Close)
	tlsPort = portOf(t, tlsSrv.URL)
	plainPort = portOf(t, plainSrv.URL)

	list, err := ParseAllowlist([]string{
		"allowed.test:" + strconv.Itoa(tlsPort), "allowed.test:" + strconv.Itoa(plainPort),
		"loopback.test:" + strconv.Itoa(tlsPort),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = &recorder{}
	p := &Proxy{
		List:       list,
		ReportOnly: reportOnly,
		Log:        rec.log,
		Resolver:   fakeResolver{"allowed.test": "127.0.0.1", "denied.test": "127.0.0.1", "loopback.test": "127.0.0.2"},
		// Loopback stands in for the internet here, except 127.0.0.2,
		// which plays a listed name resolving to a forbidden address.
		AllowAddr: func(a netip.Addr) bool { return a != netip.MustParseAddr("127.0.0.2") },
	}
	ps := httptest.NewServer(p)
	t.Cleanup(ps.Close)
	u, _ := url.Parse(ps.URL)
	return u, tlsPort, plainPort, rec
}

func portOf(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(u.Port())
	return p
}

func client(proxyURL *url.URL) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test server's self-signed cert
	}}
}

func get(t *testing.T, c *http.Client, raw string) (int, string, error) {
	t.Helper()
	resp, err := c.Get(raw)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

func TestConnectToListedHost(t *testing.T) {
	pu, tlsPort, _, rec := setup(t, false)
	code, body, err := get(t, client(pu), fmt.Sprintf("https://allowed.test:%d/x", tlsPort))
	if err != nil || code != 200 || !strings.HasPrefix(body, "hello allowed.test") {
		t.Fatalf("got %d %q %v", code, body, err)
	}
	ev := rec.all()
	if len(ev) != 1 || !ev[0].Allowed || ev[0].Method != "CONNECT" || ev[0].Host != "allowed.test" || ev[0].Reason != "" {
		t.Errorf("events = %+v", ev)
	}
}

func TestConnectToUnlistedHostIsRefused(t *testing.T) {
	pu, tlsPort, _, rec := setup(t, false)
	_, _, err := get(t, client(pu), fmt.Sprintf("https://denied.test:%d/x", tlsPort))
	if err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("err = %v, want a 403 from the proxy", err)
	}
	ev := rec.all()
	if len(ev) != 1 || ev[0].Allowed || ev[0].Host != "denied.test" || ev[0].Reason == "" {
		t.Errorf("events = %+v", ev)
	}
}

func TestListedHostOnOtherPortIsRefused(t *testing.T) {
	pu, _, plainPort, _ := setup(t, false)
	// allowed.test is listed on plainPort, not on 8443.
	_ = plainPort
	_, _, err := get(t, client(pu), "https://allowed.test:8443/x")
	if err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("err = %v, want 403", err)
	}
}

func TestIPLiteralIsRefusedUnlessListed(t *testing.T) {
	pu, tlsPort, _, _ := setup(t, false)
	_, _, err := get(t, client(pu), fmt.Sprintf("https://127.0.0.1:%d/x", tlsPort))
	if err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("err = %v, want 403", err)
	}
}

func TestListedNameResolvingToForbiddenAddressFails(t *testing.T) {
	pu, tlsPort, _, _ := setup(t, false)
	_, _, err := get(t, client(pu), fmt.Sprintf("https://loopback.test:%d/x", tlsPort))
	if err == nil || !strings.Contains(err.Error(), "Bad Gateway") {
		t.Fatalf("err = %v, want 502", err)
	}
}

// TestAddressRefusalIsLogged checks that a request refused by address has
// a refused event, over CONNECT and plain HTTP, for a listed host and, in
// report-only mode, an unlisted one check had let through; and that a
// dial that merely fails has none.
func TestAddressRefusalIsLogged(t *testing.T) {
	pu, tlsPort, plainPort, rec := setup(t, true)
	for _, u := range []string{
		fmt.Sprintf("https://loopback.test:%d/x", tlsPort),
		fmt.Sprintf("http://loopback.test:%d/x", plainPort),
		fmt.Sprintf("http://127.0.0.2:%d/x", plainPort),
	} {
		_, _, _ = get(t, client(pu), u)
	}
	ev := rec.all()
	if len(ev) != 6 {
		t.Fatalf("events = %+v, want two for each request", ev)
	}
	for i, want := range []string{
		"CONNECT loopback.test " + strconv.Itoa(tlsPort),
		"GET loopback.test " + strconv.Itoa(plainPort),
		"GET 127.0.0.2 " + strconv.Itoa(plainPort),
	} {
		e := ev[2*i+1]
		if !ev[2*i].Allowed || e.Allowed || e.Reason != "no permitted address" || fmt.Sprintf("%s %s %d", e.Method, e.Host, e.Port) != want {
			t.Errorf("events %+v, want %s let through, then refused by address", ev[2*i:2*i+2], want)
		}
	}
	code, _, err := get(t, client(pu), "http://nowhere.test/x")
	if err != nil || code != http.StatusBadGateway {
		t.Fatalf("got %d %v", code, err)
	}
	if ev := rec.all()[6:]; len(ev) != 1 || !ev[0].Allowed {
		t.Errorf("a failed lookup logged %+v", ev)
	}
}

func TestPlainHTTPForward(t *testing.T) {
	pu, _, plainPort, rec := setup(t, false)
	c := client(pu)
	code, body, err := get(t, c, fmt.Sprintf("http://allowed.test:%d/x", plainPort))
	if err != nil || code != 200 || !strings.HasPrefix(body, "hello allowed.test") {
		t.Fatalf("got %d %q %v", code, body, err)
	}
	// Proxy-Authorization is a hop header and never reaches upstream.
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://allowed.test:%d/x", plainPort), nil)
	req.Header.Set("Proxy-Authorization", "Basic c2VjcmV0")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(b), `proxy-auth=""`) {
		t.Errorf("upstream saw a proxy header: %s", b)
	}
	code, _, err = get(t, c, fmt.Sprintf("http://denied.test:%d/x", plainPort))
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("unlisted plain request: %d %v", code, err)
	}
	if ev := rec.all(); len(ev) != 3 || ev[2].Allowed {
		t.Errorf("events = %+v", ev)
	}
}

func TestReportOnlyLetsUnlistedThroughAndLogsIt(t *testing.T) {
	pu, tlsPort, _, rec := setup(t, true)
	code, _, err := get(t, client(pu), fmt.Sprintf("https://denied.test:%d/x", tlsPort))
	if err != nil || code != 200 {
		t.Fatalf("got %d %v", code, err)
	}
	ev := rec.all()
	if len(ev) != 1 || !ev[0].Allowed || ev[0].Reason == "" {
		t.Errorf("events = %+v, want allowed with a reason", ev)
	}
}

func TestNonProxyRequestIsRefused(t *testing.T) {
	pu, _, _, _ := setup(t, false)
	resp, err := http.Get(pu.String() + "/hello")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

func TestConnectForwardsBytesSentWithTheRequest(t *testing.T) {
	// An echo server stands in for upstream; the client pipelines data
	// right after the CONNECT request.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	list, _ := ParseAllowlist([]string{"echo.test:" + strconv.Itoa(port)})
	ps := httptest.NewServer(&Proxy{List: list, Resolver: fakeResolver{"echo.test": "127.0.0.1"}, AllowAddr: func(netip.Addr) bool { return true }})
	t.Cleanup(ps.Close)

	c, err := net.Dial("tcp", strings.TrimPrefix(ps.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprintf(c, "CONNECT echo.test:%d HTTP/1.1\r\nHost: echo.test:%d\r\n\r\nping", port, port)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo = %q %v", buf, err)
	}
}

func TestWildcardStopsAtPublicSuffix(t *testing.T) {
	a, err := ParseAllowlist([]string{"*.amazonaws.com", "*.core.windows.net", "*.github.io", "*.example.com", "*.corp.internal"})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]bool{
		"x.s3.amazonaws.com":           false, // s3.amazonaws.com is a public suffix
		"anyone.blob.core.windows.net": false,
		"anyone.github.io":             false,
		"ec2.amazonaws.com":            true,
		"cdn.example.com":              true,
		"a.b.example.com":              true,
		"git.corp.internal":            true,
	} {
		if got := a.Allows(host, 443); got != want {
			t.Errorf("%s: allowed %v, want %v", host, got, want)
		}
	}
}
