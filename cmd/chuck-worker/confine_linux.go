//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"github.com/showmethebots/chuck/internal/egress"
	"github.com/showmethebots/chuck/internal/worker"
)

// confineRoot confines the run's egress (#62). chuck-worker must start as
// root for it. It
//
//  1. parses the spec's allowlist;
//  2. creates a network namespace with only a loopback, and serves the
//     allowlist proxy on the namespace's 127.0.0.1 while the proxy dials
//     out from the root namespace, to no private address and none of the
//     Machine's own except CHUCK_URL's (allowAddr, #68);
//  3. closes Fly's API socket to everyone but root (#68), since a network
//     namespace does not block Unix sockets;
//  4. drops the whole process, every thread included, to the image's
//     worker user, so nothing after this step runs as root, and checks
//     that the socket refuses that user;
//  5. makes every command the worker starts (git, validate.setup, claude)
//     start inside the namespace, with HTTPS_PROXY pointing at the proxy.
//
// A command in the namespace has no route out and no resolver: the proxy
// is the only thing it can reach. The proxy runs report-only for now
// (Clark's decision 3 on #62): a host off the list is let through and
// logged, so a repo's real hosts can be collected before the list is
// enforced. Each refusal goes to the log tail posted with the verdict
// and, for validate, to evidence/egress.log. The address check is not
// report-only: a refused address answers 502, and is logged as refused.
//
// On error nothing started outlives the call, though the privileges may
// already be dropped; Run then posts an error verdict without starting
// anything.
func (w *runner) confineRoot(spec worker.Spec) (func(), error) {
	list, err := egress.ParseAllowlist(spec.Egress)
	if err != nil {
		return nil, fmt.Errorf("allowlist: %w", err)
	}
	uid, gid, err := lookupWorker(workerUser)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	chuck := chuckAddrs(ctx, w.url, net.DefaultResolver.LookupNetIP, net.InterfaceAddrs)
	for _, a := range chuck {
		w.logf("egress: %s is private or this machine's own, but CHUCK_URL is there: allowed through the proxy", a)
	}
	ns, err := egress.NewNamespace()
	if err != nil {
		return nil, err
	}
	ln, err := ns.Listen("127.0.0.1:0")
	if err != nil {
		ns.Close()
		return nil, fmt.Errorf("proxy listener: %w", err)
	}
	srv := &http.Server{
		Handler: &egress.Proxy{List: list, ReportOnly: true, Log: w.egressEvent,
			AllowAddr: allowAddr(chuck, net.InterfaceAddrs)},
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	stop := func() { _ = srv.Close(); ns.Close() }
	if err := closeSocket(flyAPI); err != nil {
		stop()
		return nil, err
	}
	if err := dropTo(uid, gid); err != nil {
		stop()
		return nil, err
	}
	if err := checkSocketClosed(flyAPI); err != nil {
		stop()
		return nil, err
	}
	w.start = ns.Start
	w.proxyEnv = proxyEnv("http://" + ln.Addr().String())
	w.logf("egress confined: %d allowlist entries, report-only", len(spec.Egress))
	return stop, nil
}

// workerUser is the image's unprivileged user (deploy/worker.Dockerfile).
var workerUser = "worker" // a var so the root-only test can use nobody

// flyAPI is the Unix socket Fly's init serves the Machines API on. Nothing
// in the worker image uses it.
var flyAPI = "/.fly/api" // a var so the root-only test can use its own

// closeSocket leaves the socket at path, if there is one, to its owner
// alone. Fly makes it 0755 root:root, which already refuses the worker
// user: connecting needs write permission. This does not rely on that.
func closeSocket(path string) error {
	if err := os.Chmod(path, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}

// checkSocketClosed tries to connect to the socket at path as the current
// user. Only a refusal for lack of permission, or no such file, passes.
func checkSocketClosed(path string) error {
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("%s still accepts connections after the privilege drop", path)
	}
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	return fmt.Errorf("%s is not known to be closed after the privilege drop: %w", path, err)
}

func lookupWorker(name string) (int, int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, fmt.Errorf("look up user %s: %w", name, err)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err := errors.Join(err1, err2); err != nil {
		return 0, 0, fmt.Errorf("user %s: %w", name, err)
	}
	if uid == 0 || gid == 0 {
		return 0, 0, fmt.Errorf("user %s is root", name)
	}
	return uid, gid, nil
}

// dropTo sets the groups, gid and uid of every thread in the process.
// Go applies these to all threads, the namespace's locked thread
// included, so whatever it forks is the worker user. A uid change from
// root clears every capability.
func dropTo(uid, gid int) error {
	if err := syscall.Setgroups(nil); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}
	if os.Geteuid() != uid || os.Getuid() != uid || os.Getegid() != gid {
		return errors.New("privileges were not dropped")
	}
	// Going back must fail.
	if syscall.Setuid(0) == nil {
		return errors.New("could regain root after the drop")
	}
	return nil
}
