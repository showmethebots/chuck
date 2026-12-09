//go:build linux

package egress

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// Namespace is a network namespace with only a loopback interface: no
// route out and no resolver. Listen opens a socket inside it, so the
// proxy can serve on the namespace's 127.0.0.1 while dialling out from
// the root namespace; Start runs a command inside it. Creating one needs
// CAP_SYS_ADMIN (in practice, root).
//
// Namespaces belong to threads, so one OS thread is locked into the new
// namespace for the Namespace's life and does all its work. Go never
// reuses a thread that exits while locked, so Close ends it.
type Namespace struct {
	calls     chan func()
	done      chan struct{}
	closeOnce sync.Once
}

// NewNamespace creates the namespace and brings its loopback up.
func NewNamespace() (*Namespace, error) {
	n := &Namespace{calls: make(chan func()), done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		// Never unlocked: the thread is in the new namespace and must die
		// with this goroutine.
		if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
			ready <- fmt.Errorf("unshare network namespace: %w", err)
			return
		}
		// no_new_privs is per thread and inherited by every child forked
		// from it, so nothing Start runs can gain privileges through a
		// setuid binary or file capabilities.
		if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 {
			ready <- fmt.Errorf("set no_new_privs: %w", e)
			return
		}
		if err := loopbackUp(); err != nil {
			ready <- err
			return
		}
		ready <- nil
		for {
			select {
			case f := <-n.calls:
				f()
			case <-n.done:
				return
			}
		}
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return n, nil
}

// prSetNoNewPrivs is PR_SET_NO_NEW_PRIVS from linux/prctl.h; package
// syscall does not define it on every architecture.
const prSetNoNewPrivs = 38

var errClosed = errors.New("egress: namespace closed")

// do runs f on the namespace's thread.
func (n *Namespace) do(f func()) error {
	finished := make(chan struct{})
	select {
	case n.calls <- func() { f(); close(finished) }:
		<-finished
		return nil
	case <-n.done:
		return errClosed
	}
}

// Listen opens a TCP listener inside the namespace. Connections it
// accepts come from inside; what the handler dials goes out from the
// caller's namespace.
func (n *Namespace) Listen(addr string) (net.Listener, error) {
	var ln net.Listener
	var err error
	if derr := n.do(func() { ln, err = net.Listen("tcp", addr) }); derr != nil {
		return nil, derr
	}
	return ln, err
}

// Start starts cmd inside the namespace. A forked child inherits the
// forking thread's namespaces, so starting it from the namespace's thread
// is enough. cmd.SysProcAttr may set credentials and the like, but must
// not ask for new namespaces of its own.
func (n *Namespace) Start(cmd *exec.Cmd) error {
	var err error
	if derr := n.do(func() { err = cmd.Start() }); derr != nil {
		return derr
	}
	return err
}

// Close ends the namespace's thread. The namespace itself is freed once
// the last process and socket in it are gone.
func (n *Namespace) Close() {
	n.closeOnce.Do(func() { close(n.done) })
}

// loopbackUp sets IFF_UP on lo with SIOCSIFFLAGS, without netlink.
func loopbackUp() error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("loopback socket: %w", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	var req struct {
		name  [syscall.IFNAMSIZ]byte
		flags uint16
		_     [22]byte // the rest of struct ifreq
	}
	copy(req.name[:], "lo")
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCGIFFLAGS, uintptr(unsafe.Pointer(&req))); e != 0 {
		return fmt.Errorf("read lo flags: %w", e)
	}
	req.flags |= syscall.IFF_UP
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCSIFFLAGS, uintptr(unsafe.Pointer(&req))); e != 0 {
		return fmt.Errorf("bring lo up: %w", e)
	}
	return nil
}
