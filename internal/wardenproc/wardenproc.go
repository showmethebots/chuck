// Package wardenproc runs the warden's rules (#200) in a process of their
// own. They read files a builder wrote, and one made to use up memory or
// time must cost its own review, never chuck, which is the merge gate. The
// process gets the change on its standard input and nothing else: no
// environment, so none of chuck's keys.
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
	"runtime/debug"
	"syscall"
	"time"

	"github.com/showmethebots/chuck/internal/powers"
	"github.com/showmethebots/chuck/internal/warden"
)

// Command is the chuck subcommand that is the process.
const Command = "warden-check"

const (
	// maxMemory bounds what the process may write to, in bytes: chuck's
	// Machine has 512 MB for everything. Go collects harder from
	// softMemory on.
	maxMemory  = 256 << 20
	softMemory = 160 << 20
	// maxOutput bounds what is read back: a report and a prompt.
	maxOutput = 4 << 20
	// maxTime is a wide bound: the slowest change of the past took under
	// a second.
	maxTime = 2 * time.Minute
)

// Runner starts the process. Its zero value is chuck's own binary.
type Runner struct {
	// Args are the command and its arguments, for tests.
	Args []string
	// Time is maxTime when zero.
	Time time.Duration
}

// Examine is warden.Examine, run in the process. When the process dies of
// the change, or takes too long, that is the answer: warden.Unfinished. An
// error is chuck's own trouble, so the caller tries again.
func (r Runner) Examine(ctx context.Context, in warden.Input) (warden.Examined, error) {
	args := r.Args
	if args == nil {
		self, err := os.Executable()
		if err != nil {
			return warden.Examined{}, err
		}
		args = []string{self, Command}
	}
	limit := r.Time
	if limit == 0 {
		limit = maxTime
	}
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(tctx, args[0], args[1:]...)
	cmd.Env = []string{} // not nil, which is all of chuck's
	cmd.Dir = "/"
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return warden.Examined{}, err
	}
	out := &capped{max: maxOutput}
	cmd.Stdout = out
	if err := cmd.Start(); err != nil {
		return warden.Examined{}, fmt.Errorf("start the warden's check: %w", err)
	}
	// A failed write means the process has died, which Wait says better.
	_ = writeInput(stdin, in)
	_ = stdin.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return warden.Examined{}, ctx.Err() // chuck is stopping
	}
	var ex warden.Examined
	if err != nil || out.over || json.Unmarshal(out.b.Bytes(), &ex) != nil || ex.Report.Verdict == "" {
		return warden.Unfinished(in), nil
	}
	return ex, nil
}

// Main is the process: a change on r, what the rules make of it on w.
func Main(r io.Reader, w io.Writer) error {
	if err := limitMemory(); err != nil {
		return err
	}
	in, err := readInput(r)
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(warden.Examine(in))
}

// limitMemory makes the process die rather than take more than its share.
func limitMemory() error {
	// Should the whole Machine run short, the kernel ends this process
	// first. Only Linux has the file; without it the limit still holds.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	debug.SetMemoryLimit(softMemory)
	lim := syscall.Rlimit{Cur: maxMemory, Max: maxMemory}
	if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &lim); err != nil {
		return fmt.Errorf("limit memory: %w", err)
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
