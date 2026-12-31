// Package wardenproc runs the warden's rules (#200) and the powers check
// (#196) each in a process of its own. They read files a builder wrote, and
// one made to use up memory or time must cost its own review, never chuck,
// which is the merge gate. The process gets the change on its standard input
// and nothing else: no environment, so none of chuck's keys, and when chuck
// is root, a user with no rights of its own.
package wardenproc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/showmethebots/chuck/internal/powers"
	"github.com/showmethebots/chuck/internal/warden"
)

// The chuck subcommands that are the process.
const (
	WardenCommand = "warden-check"
	PowersCommand = "powers-check"
)

// limits are what one process may use.
type limits struct {
	// memory bounds what it may write to, in bytes. Go collects harder
	// from soft on.
	memory uint64
	soft   int64
	// time bounds its life, and its use of the CPU.
	time time.Duration
	// nice is its priority: 0 is chuck's own, and at 19, the lowest, chuck's
	// own work goes first.
	nice int
}

// limitsOf holds each command's limits. chuck's Machine has 512 MB for
// everything, and the two may run at once. The warden's time is a wide
// bound: the slowest change of the past took under a second. The powers
// check's is short, since the engine waits for it with its lock held, and it
// keeps chuck's own priority: behind other work, that wait would grow.
var limitsOf = map[string]limits{
	WardenCommand: {memory: 256 << 20, soft: 160 << 20, time: 2 * time.Minute, nice: 19},
	PowersCommand: {memory: 160 << 20, soft: 80 << 20, time: 20 * time.Second},
}

const (
	// maxOutput bounds what is read back: a report and a prompt.
	maxOutput = 4 << 20
	// ownID is the user and group the process gets when chuck is root.
	// Nothing else runs as it and it owns no file.
	ownID = 64205
)

// Runner starts the process. Its zero value is chuck's own binary.
type Runner struct {
	// Args are the command and its arguments, for tests.
	Args []string
	// Time is the command's own when zero.
	Time time.Duration
}

// Examine is warden.Examine, run in the process. When the process dies of
// the change, or takes too long, that is the answer: warden.Unfinished. An
// error is chuck's own trouble, so the caller tries again.
func (r Runner) Examine(ctx context.Context, in warden.Input) (warden.Examined, error) {
	var ex warden.Examined
	end, err := r.run(ctx, WardenCommand, func(w io.Writer) error { return writeInput(w, in) },
		func(b []byte) bool { return json.Unmarshal(b, &ex) == nil && ex.Report.Verdict != "" })
	if err != nil {
		return warden.Examined{}, err
	}
	if end.why != "" {
		return warden.Unfinished(in, end.why, end.log), nil
	}
	return ex, nil
}

// Scan is powers.Scan, run in the process, and powers.Unfinished as
// Examine's is warden.Unfinished.
func (r Runner) Scan(ctx context.Context, in powers.Input) (powers.Report, error) {
	var rep powers.Report
	end, err := r.run(ctx, PowersCommand, func(w io.Writer) error { return writeInput(w, warden.Input{Powers: in}) },
		func(b []byte) bool { return json.Unmarshal(b, &rep) == nil && rep.Verdict != "" })
	if err != nil {
		return powers.Report{}, err
	}
	if end.why != "" {
		return powers.Unfinished(in, end.why, end.log), nil
	}
	return rep, nil
}

// ending is how a process that gave no answer ended: why is fixed words for
// the card, "" when it did answer, and log all chuck knows, for its log.
type ending struct{ why, log string }

// What a card says of a check that did not finish, after "the rules" or
// "the check".
const (
	ranOutOfTime   = "ran out of time"
	ranOutOfMemory = "ran out of memory"
	crashed        = "crashed"
	wasKilled      = "ended without a word"
	didNotStart    = "could not start"
	noAnswer       = "gave no answer chuck can read"
)

func (r Runner) run(ctx context.Context, command string, write func(io.Writer) error, read func([]byte) bool) (ending, error) {
	args := r.Args
	if args == nil {
		self, err := os.Executable()
		if err != nil {
			return ending{}, err
		}
		args = []string{self, command}
	}
	limit := r.Time
	if limit == 0 {
		limit = limitsOf[command].time
	}
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(tctx, args[0], args[1:]...)
	cmd.Env = []string{} // not nil, which is all of chuck's
	cmd.Dir = "/"
	cmd.WaitDelay = 5 * time.Second
	// A group of its own, so that lowering the group's priority lowers
	// every thread of this process and nothing of chuck's.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: ownID, Gid: ownID}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ending{}, err
	}
	out, said := &capped{max: maxOutput}, &ends{}
	cmd.Stdout, cmd.Stderr = out, said
	if err := cmd.Start(); err != nil {
		return ending{}, fmt.Errorf("start %s: %w", command, err)
	}
	// A failed write means the process has died, which Wait says better.
	_ = write(stdin)
	_ = stdin.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ending{}, ctx.Err() // chuck is stopping
	}
	why := ""
	switch {
	case err != nil:
		why = whyEnded(tctx.Err() != nil, cmd.ProcessState, said.String())
	case out.over || !read(out.b.Bytes()):
		why, err = noAnswer, fmt.Errorf("%d bytes of answer, over the limit: %t", out.b.Len(), out.over)
	default:
		return ending{}, nil
	}
	return ending{why: why, log: fmt.Sprintf("%v: %s", err, said)}, nil
}

// saysLate is the process's last word when it has used up its CPU time.
const saysLate = "SIGXCPU: out of CPU time"

// whyEnded reads how a process died from its exit and its first words, which
// are Go's or this package's: a panic's text, which may be the change's,
// only ever follows "panic:".
func whyEnded(late bool, ps *os.ProcessState, said string) string {
	ws, _ := ps.Sys().(syscall.WaitStatus)
	first, _, _ := strings.Cut(said, "\n")
	switch {
	case late || first == saysLate:
		return ranOutOfTime
	case strings.HasPrefix(first, "runtime: out of memory"), strings.HasPrefix(first, "runtime: cannot allocate"),
		strings.HasPrefix(first, "runtime: failed to create new OS thread"), strings.HasPrefix(first, "runtime/cgo: pthread_create failed"),
		strings.HasPrefix(first, "fatal error: ") && strings.Contains(first, "memory"):
		return ranOutOfMemory
	case ws.Signaled():
		return wasKilled
	case ws.ExitStatus() == 1: // what chuck exits with when Main says no
		return didNotStart
	}
	return crashed
}

// Is says whether a chuck subcommand is one of the process's.
func Is(command string) bool { return limitsOf[command].time != 0 }

// Main is the process: a change on r, what the command's check makes of it
// on w.
func Main(command string, r io.Reader, w io.Writer) error {
	if err := setLimits(limitsOf[command]); err != nil {
		return err
	}
	in, err := readInput(r)
	if err != nil {
		return fmt.Errorf("read the change: %w", err)
	}
	if command == PowersCommand {
		return json.NewEncoder(w).Encode(powers.Scan(in.Powers))
	}
	return json.NewEncoder(w).Encode(warden.Examine(in))
}

// setLimits makes the process die rather than take more than its share. The
// kernel keeps them, so they hold when chuck has gone.
func setLimits(l limits) error {
	// Should the whole Machine run short, the kernel ends this process
	// first. Only Linux has the file; without it the limit still holds.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	debug.SetMemoryLimit(l.soft)
	// chuck's Machine has one CPU, and in a build with cgo each thread's
	// stack counts as 8 MB of what follows.
	runtime.GOMAXPROCS(1)
	if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: l.memory, Max: l.memory}); err != nil {
		return fmt.Errorf("limit memory: %w", err)
	}
	// The kernel asks at the first of the two, when this says why and
	// ends, and ends it at the second. Go itself would ignore the asking.
	late := make(chan os.Signal, 1)
	signal.Notify(late, syscall.SIGXCPU)
	go func() {
		<-late
		fmt.Fprintln(os.Stderr, saysLate)
		os.Exit(2)
	}()
	sec := uint64(l.time / time.Second)
	if err := syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: sec, Max: sec + 5}); err != nil {
		return fmt.Errorf("limit time: %w", err)
	}
	if l.nice == 0 {
		return nil // as it is
	}
	// Linux keeps a priority for each thread: the group is all of them.
	if err := syscall.Setpriority(syscall.PRIO_PGRP, 0, l.nice); err != nil {
		return fmt.Errorf("lower the priority: %w", err)
	}
	return nil
}

// writeInput sends a change part by part, so neither side holds a second
// copy of all of it: the input without its files, then each file.
func writeInput(w io.Writer, in warden.Input) error {
	head := in
	head.Kernel, head.Context, head.Powers.Changes, head.Powers.Manifests = nil, nil, nil, nil
	enc := json.NewEncoder(w)
	if err := errors.Join(enc.Encode(head), enc.Encode([]int{len(in.Kernel), len(in.Context), len(in.Powers.Changes), len(in.Powers.Manifests)})); err != nil {
		return err
	}
	return errors.Join(writeAll(enc, in.Kernel), writeAll(enc, in.Context), writeAll(enc, in.Powers.Changes), writeAll(enc, in.Powers.Manifests))
}

func readInput(r io.Reader) (warden.Input, error) {
	var in warden.Input
	var n [4]int
	dec := json.NewDecoder(bufio.NewReader(r))
	if err := errors.Join(dec.Decode(&in), dec.Decode(&n)); err != nil {
		return in, err
	}
	err := errors.Join(readAll(dec, n[0], &in.Kernel), readAll(dec, n[1], &in.Context),
		readAll(dec, n[2], &in.Powers.Changes), readAll(dec, n[3], &in.Powers.Manifests))
	return in, err
}

type part interface {
	warden.File | warden.Doc | powers.Change | powers.Manifest
}

func writeAll[T part](enc *json.Encoder, all []T) error {
	for _, v := range all {
		if err := enc.Encode(v); err != nil {
			return err
		}
	}
	return nil
}

func readAll[T part](dec *json.Decoder, n int, all *[]T) error {
	for range n {
		var v T
		if err := dec.Decode(&v); err != nil {
			return err
		}
		*all = append(*all, v)
	}
	return nil
}

// capped keeps up to max bytes of what is written, and says when there was
// more. It does not embed the buffer, whose ReadFrom would go round Write.
type capped struct {
	b    bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > c.max {
		c.over = true
		return len(p), nil
	}
	return c.b.Write(p)
}

// maxSaid bounds each end of the error output that ends keeps.
const maxSaid = 2 << 10

// ends keeps the start of what is written, where Go says why it died, and
// the end.
type ends struct {
	head, tail []byte
	cut        bool
}

func (e *ends) Write(p []byte) (int, error) {
	n := len(p)
	if room := maxSaid - len(e.head); room > 0 {
		k := min(room, len(p))
		e.head, p = append(e.head, p[:k]...), p[k:]
	}
	e.tail = append(e.tail, p...)
	if over := len(e.tail) - maxSaid; over > 0 {
		e.tail, e.cut = append(e.tail[:0], e.tail[over:]...), true
	}
	return n, nil
}

func (e *ends) String() string {
	if e.cut {
		return string(e.head) + "\n[...]\n" + string(e.tail)
	}
	return string(e.head) + string(e.tail)
}
