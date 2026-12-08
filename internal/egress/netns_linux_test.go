//go:build linux

package egress

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestNamespaceConfinesChild is the root-only proof for #62: a process
// started in the Namespace, as an unprivileged user, cannot connect to a
// host directly or resolve a name, reaches a listed host through the
// proxy, and is refused an unlisted one. Run it with
// sudo go test -run TestNamespaceConfinesChild ./internal/egress.
func TestNamespaceConfinesChild(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}
	// Upstream listens on the root namespace's loopback, which the
	// namespace cannot see: its 127.0.0.1 is its own.
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "upstream "+r.Host)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = upSrv.Serve(up) }()
	t.Cleanup(func() { _ = upSrv.Close() })
	upPort := up.Addr().(*net.TCPAddr).Port

	ns, err := NewNamespace()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ns.Close)
	ln, err := ns.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	list, err := ParseAllowlist([]string{"allowed.test:" + strconv.Itoa(upPort)})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	proxy := &Proxy{List: list, Log: rec.log, Resolver: fakeResolver{
		"allowed.test": "127.0.0.1", "denied.test": "127.0.0.1",
	}, AllowAddr: func(netip.Addr) bool { return true }}
	psrv := &http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = psrv.Serve(ln) }()
	t.Cleanup(func() { _ = psrv.Close() })

	// The proxy is reachable from the root namespace only through the
	// namespace's loopback, so it must not answer on the root's.
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = c.Close()
		t.Error("the proxy's listener answered from the root namespace")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestNamespaceProbe$", "-test.v")
	cmd.Env = []string{
		"EGRESS_PROBE=1",
		"PROBE_PROXY=http://" + ln.Addr().String(),
		"PROBE_DIRECT=" + up.Addr().String() + ",1.1.1.1:443,[2606:4700:4700::1111]:443",
		"PROBE_PORT=" + strconv.Itoa(upPort),
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	cmd.Dir = "/"
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := ns.Start(cmd); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	t.Logf("probe output:\n%s", out.String())
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}
	var refused bool
	for _, e := range rec.all() {
		if e.Host == "denied.test" && !e.Allowed {
			refused = true
		}
	}
	if !refused {
		t.Errorf("no refusal logged for denied.test: %+v", rec.all())
	}
}

// TestNamespaceProbe runs inside the namespace, started by
// TestNamespaceConfinesChild; on its own it skips.
func TestNamespaceProbe(t *testing.T) {
	if os.Getenv("EGRESS_PROBE") != "1" {
		t.Skip("runs only inside TestNamespaceConfinesChild")
	}
	t.Logf("uid %d", os.Getuid())
	if os.Getuid() == 0 {
		t.Fatal("probe runs as root")
	}

	// 1. No direct route out: not to upstream on the root namespace's
	// loopback, nor to the internet.
	for _, addr := range strings.Split(os.Getenv("PROBE_DIRECT"), ",") {
		if c, err := net.DialTimeout("tcp", addr, 3*time.Second); err == nil {
			_ = c.Close()
			t.Errorf("direct connection to %s succeeded", addr)
		} else {
			t.Logf("direct dial to %s failed: %v", addr, err)
		}
	}
	// 2. No resolver.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if addrs, err := net.DefaultResolver.LookupHost(ctx, "github.com"); err == nil {
		t.Errorf("DNS lookup succeeded: %v", addrs)
	} else {
		t.Logf("DNS lookup failed: %v", err)
	}
	// 3. Through the proxy: the listed host answers, the unlisted is refused.
	pu, err := url.Parse(os.Getenv("PROBE_PROXY"))
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	port := os.Getenv("PROBE_PORT")
	for host, want := range map[string]int{"allowed.test": 200, "denied.test": 403} {
		resp, err := c.Get(fmt.Sprintf("http://%s:%s/", host, port))
		if err != nil {
			t.Errorf("%s: %v", host, err)
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Logf("%s via proxy: %d %q", host, resp.StatusCode, strings.TrimSpace(string(b)))
		if resp.StatusCode != want {
			t.Errorf("%s: status %d, want %d", host, resp.StatusCode, want)
		}
	}
	// 4. Only loopback exists.
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Name != "lo" {
			t.Errorf("unexpected interface %q in the namespace", i.Name)
		}
	}
}
