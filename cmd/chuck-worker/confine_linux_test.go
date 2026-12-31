//go:build linux

package main

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// The Machine TestConfineRootEndToEnd builds. Each address is on the
// loopback of the child's own network namespace, which makes its whole
// subnet answer there, so the other addresses of a subnet play hosts
// elsewhere: 198.51.100.0/24 is the internet, 10.1.0.0/16 the private
// network. ownPublic is alone in its subnet.
const (
	ownPrivate   = "10.1.0.2"
	otherPrivate = "10.1.0.9"
	chuckPrivate = "10.1.0.7"
	chuckShared  = "100.64.0.7"
	ownPublic    = "203.0.113.9"
	internet     = "198.51.100.77"
	chuckPublic  = "198.51.100.7"
)

var machineNets = []string{
	ownPrivate + "/16", "10.0.0.2/24", "172.16.0.2/24", "192.168.0.2/24", "100.64.0.2/24",
	ownPublic + "/32", "198.51.100.1/24",
}

// machineHosts is the child's /etc/hosts. The runs' allowlist holds every
// name but unlisted.test.
const machineHosts = `127.0.0.1 localhost
10.0.0.1 a10.test
172.16.0.1 a172.test
192.168.0.1 a192.test
fdaa::2 afdaa.test
100.64.0.1 a100.test
` + ownPrivate + ` ownprivate.test
` + ownPublic + ` ownpublic.test
` + otherPrivate + ` other.test
` + internet + ` listed.test unlisted.test
` + chuckPrivate + ` chuck.test
` + chuckShared + ` chuck.test
`

// confineCases are the runs TestConfineRootEndToEnd makes, each in a child
// process of its own, since a run drops root for good.
var confineCases = map[string]func(*testing.T, *confined){
	"public chuck":  confinePublicChuck,
	"private chuck": confinePrivateChuck,
	"no fly api":    confineNoSocket,
	"fly api owned by worker": func(t *testing.T, c *confined) {
		c.listenSocket(t)
		if err := os.Chown(flyAPI, c.uid, c.gid); err != nil {
			t.Fatal(err)
		}
		c.runRefused(t)
	},
	"fly api answers something else": func(t *testing.T, c *confined) {
		// A dead socket the worker user owns: connection refused.
		l := c.listenSocket(t)
		l.SetUnlinkOnClose(false)
		_ = l.Close()
		if err := os.Chown(flyAPI, c.uid, c.gid); err != nil {
			t.Fatal(err)
		}
		c.runRefused(t)
	},
}

// TestConfineRootEndToEnd is the root-only proof that chuck-worker
// confines a run: as root it does whole runs in child processes with the
// real confineRoot, and the fake claude checks it is not root, cannot
// dial out directly, reaches the network only through the proxy, which
// logs an unlisted host, and reaches neither a private address, the
// Machine's own, nor Fly's API socket. Run it with
// sudo go test -run TestConfineRootEndToEnd ./cmd/chuck-worker.
func TestConfineRootEndToEnd(t *testing.T) {
	if name := os.Getenv("CHUCK_CONFINE_CHILD"); name != "" {
		confineCases[name](t, newConfined(t))
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace and drop privileges")
	}
	for name := range confineCases {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestConfineRootEndToEnd$", "-test.v")
			cmd.Env = append(os.Environ(), "CHUCK_CONFINE_CHILD="+name)
			// Its own network and mounts: the Machine's addresses and
			// /etc/hosts.
			cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNET | syscall.CLONE_NEWNS}
			out, err := cmd.CombinedOutput()
			t.Logf("child:\n%s", out)
			if err != nil {
				t.Fatalf("child: %v", err)
			}
		})
	}
}

// confined is one child's Machine: a run set up but not started, and a
// server on every address of the Machine that records which were reached.
type confined struct {
	w        *runner
	f        *fakeChuck
	home     string
	uid, gid int
	port     string // every address answers on it

	mu   sync.Mutex
	hits map[string]int // local address reached, and how often
}

func newConfined(t *testing.T) *confined {
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody user")
	}
	workerUser = "nobody"
	c := &confined{hits: map[string]int{}}
	c.uid, _ = strconv.Atoi(nobody.Uid)
	c.gid, _ = strconv.Atoi(nobody.Gid)
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte(machineHosts), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount(hosts, "/etc/hosts", "", syscall.MS_BIND, ""); err != nil {
		t.Fatalf("mount hosts: %v", err)
	}
	addMachineNets(t)

	spec := baseSpec("validate")
	spec.Setup = `touch "$HOME/setup.ran"`
	c.f = newFakeChuck(t, spec)
	base := origin(t)
	c.f.spec.Ref = gitT(t, filepath.Join(base, "acme", "shop.git"), "rev-parse", "main")
	// The fake claude runs $HOME/probe.sh, which each case writes.
	claude := fakeClaude(t, `sh "$HOME/probe.sh" > "$HOME/probe.out" 2>&1
echo '`+okResult+`'`)
	c.w, c.home = newTestRunner(t, c.f, base, claude)
	c.w.confine = c.w.confineRoot
	flyAPI = filepath.Join(t.TempDir(), "api")

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	c.port = strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local, _, _ := net.SplitHostPort(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
		c.mu.Lock()
		c.hits[local]++
		c.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/api/") {
			c.f.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, "reached %s", local)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	for _, h := range []string{"a10", "a172", "a192", "afdaa", "a100", "ownprivate", "ownpublic", "other", "listed", "chuck"} {
		c.f.spec.Egress = append(c.f.spec.Egress, h+".test:"+c.port)
	}

	// nobody must reach the origin, the fake claude and HOME, and the
	// test's cleanup runs as nobody too: hand it the test's whole temp
	// tree, which holds them all.
	tree := filepath.Dir(c.home)
	for _, dir := range []string{base, filepath.Dir(claude), filepath.Dir(flyAPI), filepath.Dir(hosts)} {
		if filepath.Dir(filepath.Clean(dir)) != tree {
			t.Fatalf("%s is not under %s", dir, tree)
		}
	}
	_ = filepath.WalkDir(tree, func(p string, _ fs.DirEntry, _ error) error {
		return os.Lchown(p, c.uid, c.gid)
	})
	for d := tree; d != os.TempDir() && d != "/"; d = filepath.Dir(d) {
		_ = os.Chmod(d, 0o755)
	}
	return c
}

// listenSocket plants a root-owned socket anyone may connect to at flyAPI.
func (c *confined) listenSocket(t *testing.T) *net.UnixListener {
	t.Helper()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: flyAPI, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if err := os.Chmod(flyAPI, 0o777); err != nil {
		t.Fatal(err)
	}
	return l
}

// run does the run, whose claude runs script, and returns what the script
// printed and the log tail. curl's own errors are in the output.
func (c *confined) run(t *testing.T, script string) (string, string) {
	t.Helper()
	probe := filepath.Join(c.home, "probe.sh")
	if err := os.WriteFile(probe, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != c.uid {
		t.Errorf("chuck-worker still runs as uid %d", os.Geteuid())
	}
	v, _, _ := c.f.posted()
	if v == nil || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	t.Logf("log tail:\n%s", v.LogTail)
	out := readFile(t, filepath.Join(c.home, "probe.out"))
	t.Logf("probe:\n%s", out)
	if _, err := os.Stat(filepath.Join(c.home, "setup.ran")); err != nil {
		t.Errorf("setup did not run: %v", err)
	}
	return out, v.LogTail
}

// runRefused does a run that must stop at the socket check: an error
// verdict naming the socket, with no token fetched and no command started.
func (c *confined) runRefused(t *testing.T) {
	t.Helper()
	if err := c.w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := c.f.posted()
	if v == nil || !strings.HasPrefix(v.Error, "egress: ") || !strings.Contains(v.Error, flyAPI) {
		t.Fatalf("verdict %+v, want an error naming %s", v, flyAPI)
	}
	t.Logf("verdict error: %s", v.Error)
	if c.f.tokens.Load() != 0 {
		t.Error("fetched a GitHub token")
	}
	for _, p := range []string{"work", ".gitconfig", "setup.ran", "claude.args"} {
		if _, err := os.Lstat(filepath.Join(c.home, p)); err == nil {
			t.Errorf("a command ran: ~/%s exists", p)
		}
	}
}

// get is a probe.sh line that asks for a URL through the proxy and prints
// "URL STATUS BODY".
func get(url string) string {
	return fmt.Sprintf("printf '%%s ' '%s'; curl -sS -m 10 -w ' %%{http_code}\\n' '%s'\n", url, url)
}

// checkRefused checks that each host was refused as an address and never
// reached.
func (c *confined) checkRefused(t *testing.T, out string, hosts []string) {
	t.Helper()
	for _, h := range hosts {
		name := strings.Trim(h, "[]")
		want := fmt.Sprintf("http://%s:%s/ egress: %s: refused: no permitted address\n 502\n", h, c.port, name)
		if !strings.Contains(out, want) {
			t.Errorf("%s was not refused by address: want %q", h, want)
		}
	}
}

func (c *confined) checkHits(t *testing.T, want ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range want {
		if c.hits[a] == 0 {
			t.Errorf("%s was not reached", a)
		}
		delete(c.hits, a)
	}
	if len(c.hits) != 0 {
		t.Errorf("reached %v", c.hits)
	}
}

// privateHosts must be refused whatever chuck's address: names on the
// allowlist, and the same addresses used directly.
var privateHosts = []string{
	"a10.test", "a172.test", "a192.test", "afdaa.test", "a100.test", "ownprivate.test", "ownpublic.test", "other.test",
	"10.0.0.1", "172.16.0.1", "192.168.0.1", "[fdaa::2]", "100.64.0.1", ownPrivate, ownPublic, otherPrivate,
}

func confinePublicChuck(t *testing.T, c *confined) {
	c.w.url = "http://" + net.JoinHostPort(chuckPublic, c.port)
	c.listenSocket(t)
	script := "id -u\n" +
		"curl -sS --noproxy '*' -m 5 http://" + net.JoinHostPort(internet, c.port) + "/ && echo DIRECT\n" +
		"curl -v --unix-socket " + flyAPI + " http://fly/v1/apps\n" +
		get("http://listed.test:"+c.port+"/") + get("http://unlisted.test:"+c.port+"/") +
		"curl -sS -m 10 https://a10.test:" + c.port + "/\n"
	for _, h := range privateHosts {
		script += get("http://" + h + ":" + c.port + "/")
	}
	out, tail := c.run(t, script)
	if !strings.HasPrefix(out, strconv.Itoa(c.uid)+"\n") {
		t.Error("claude did not run as nobody")
	}
	if strings.Contains(out, "DIRECT") {
		t.Error("claude dialled the internet directly")
	}
	if st, err := os.Stat(flyAPI); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("socket after the run: %v %v", st, err)
	}
	if !strings.Contains(out, "Permission denied") {
		t.Error("connecting to the socket did not fail with Permission denied")
	}
	c.checkRefused(t, out, privateHosts)
	// The log says so, for a host on the allowlist and one off it.
	for _, want := range []string{"GET a10.test", "CONNECT a10.test", "GET 10.0.0.1", "GET ownpublic.test"} {
		if !strings.Contains(tail, "egress: refused "+want+":"+c.port+": no permitted address\n") {
			t.Errorf("log tail does not say %s was refused", want)
		}
	}
	if !strings.Contains(out, "CONNECT tunnel failed, response 502") {
		t.Error("CONNECT to a private address was not refused")
	}
	// Report-only still: a public host off the list is let through.
	for _, h := range []string{"listed.test", "unlisted.test"} {
		if !strings.Contains(out, "http://"+h+":"+c.port+"/ reached "+internet+" 200\n") {
			t.Errorf("%s was not reached", h)
		}
	}
	if !strings.Contains(tail, "egress confined: 10 allowlist entries, report-only") ||
		!strings.Contains(tail, "would refuse (report-only, let through) GET unlisted.test:"+c.port) {
		t.Error("log tail lacks the confinement or the refusal")
	}
	if strings.Contains(tail, "CHUCK_URL") {
		t.Error("log tail names an exception for a public chuck")
	}
	c.checkHits(t, chuckPublic, internet)
}

func confinePrivateChuck(t *testing.T, c *confined) {
	c.w.url = "http://chuck.test:" + c.port
	c.listenSocket(t)
	script := get("http://" + chuckPrivate + ":" + c.port + "/")
	script += get("http://" + chuckShared + ":" + c.port + "/")
	script += get("http://chuck.test:" + c.port + "/")
	for _, h := range privateHosts {
		script += get("http://" + h + ":" + c.port + "/")
	}
	out, tail := c.run(t, script)
	for _, a := range []string{chuckPrivate, chuckShared} {
		if !strings.Contains(out, "http://"+a+":"+c.port+"/ reached "+a+" 200\n") {
			t.Errorf("chuck at %s was not reached", a)
		}
		if !strings.Contains(tail, "egress: "+a+" is private or this machine's own, but CHUCK_URL is there: allowed through the proxy\n") {
			t.Errorf("log tail does not name %s", a)
		}
	}
	if !strings.Contains(out, "http://chuck.test:"+c.port+"/ reached ") {
		t.Error("chuck was not reached by name")
	}
	if n := strings.Count(tail, "CHUCK_URL"); n != 2 {
		t.Errorf("%d exception lines, want 2", n)
	}
	c.checkRefused(t, out, privateHosts)
	c.checkHits(t, chuckPrivate, chuckShared)
}

func confineNoSocket(t *testing.T, c *confined) {
	c.run(t, "true\n")
	if _, err := os.Lstat(flyAPI); err == nil {
		t.Error("something made the socket")
	}
}

// addMachineNets brings the loopback up and gives it machineNets, with
// the ioctls ifconfig uses, so the test needs no ip command.
func addMachineNets(t *testing.T) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	type ifreq struct {
		name   [syscall.IFNAMSIZ]byte
		family uint16 // or the flags
		_      uint16
		addr   [4]byte
		_      [16]byte
	}
	ioctl := func(cmd uintptr, r *ifreq) {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), cmd, uintptr(unsafe.Pointer(r))); e != 0 {
			t.Fatalf("ioctl %#x %s: %v", cmd, r.name[:], e)
		}
	}
	up := ifreq{family: syscall.IFF_UP | syscall.IFF_RUNNING}
	copy(up.name[:], "lo")
	ioctl(syscall.SIOCSIFFLAGS, &up)
	for i, s := range machineNets {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		r := ifreq{family: syscall.AF_INET}
		copy(r.name[:], "lo:"+strconv.Itoa(i+1))
		copy(r.addr[:], ip.To4())
		ioctl(syscall.SIOCSIFADDR, &r)
		copy(r.addr[:], n.Mask)
		ioctl(syscall.SIOCSIFNETMASK, &r)
	}
}
