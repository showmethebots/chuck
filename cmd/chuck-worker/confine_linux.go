//go:build linux

package main

import (
	"errors"
	"fmt"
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
//     out from the root namespace;
//  3. drops the whole process, every thread included, to the image's
//     worker user, so nothing after this step runs as root;
//  4. makes every command the worker starts (git, validate.setup, claude)
//     start inside the namespace, with HTTPS_PROXY pointing at the proxy.
//
// A command in the namespace has no route out and no resolver: the proxy
// is the only thing it can reach. The proxy runs report-only for now
// (Clark's decision 3 on #62): a host off the list is let through and
// logged, so a repo's real hosts can be collected before the list is
// enforced. Each refusal goes to the log tail posted with the verdict
// and, for validate, to evidence/egress.log.
//
// On error nothing has been dropped or started that outlives the call,
// except when the privilege drop itself fails part way; Run then posts an
// error verdict without starting anything.
func (w *runner) confineRoot(spec worker.Spec) (func(), error) {
	list, err := egress.ParseAllowlist(spec.Egress)
	if err != nil {
		return nil, fmt.Errorf("allowlist: %w", err)
	}
	uid, gid, err := lookupWorker(workerUser)
	if err != nil {
		return nil, err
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
		Handler:           &egress.Proxy{List: list, ReportOnly: true, Log: w.egressEvent},
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	stop := func() { _ = srv.Close(); ns.Close() }
	if err := dropTo(uid, gid); err != nil {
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
