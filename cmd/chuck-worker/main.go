// Command chuck-worker is the worker image's entrypoint: one Claude Code
// headless task per ephemeral Machine. The design is the "In the Machine"
// section of docs/superpowers/specs/2026-11-03-delivery-loop-design.md.
//
// Its environment is exactly the three run variables chuck sets:
//
//	CHUCK_URL        chuck as the worker reaches it
//	CHUCK_RUN_ID     the run this Machine serves
//	CHUCK_RUN_TOKEN  the run's token; the only credential it holds
//
// plus PATH, HOME and PLAYWRIGHT_BROWSERS_PATH from the image. Everything
// else (the prompt, the GitHub token, validate's credentials) comes from
// chuck's run API.
//
// The steps:
//
//  1. GET /api/runs/{id}/spec. Started as root (the image), it then
//     confines egress to the spec's allowlist and drops to worker; see
//     confineRoot. Every later command runs inside that confinement.
//  2. GET /api/runs/{id}/token, written to the files git's credential
//     helper and gh's hosts file read, refreshed every 45 minutes.
//  3. Clone the repo at the spec's ref; evidence/ and the token files are
//     excluded from git. Validate then runs validate.setup, if any, with
//     half the time left, logging to evidence/setup.log, and tells claude
//     how it ended.
//  4. Run claude -p with the stage's schema, model and max turns, the
//     Claude proxy as ANTHROPIC_BASE_URL and the run token as
//     ANTHROPIC_API_KEY. Validate gets a restricted --allowedTools.
//  5. Five minutes before the deadline, SIGTERM claude; build and sweep
//     commit and push the tree, and the verdict is error "timeout".
//  6. POST /api/runs/{id}/verdict, retrying for ten minutes.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/showmethebots/chuck/internal/worker"
)

func main() {
	// SIGINT is Fly's default stop signal; a stop from outside still
	// tries to post what it has.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Getenv, os.Stderr))
}

// run reads the environment through getenv so tests can drive it without
// the process environment.
func run(ctx context.Context, getenv func(string) string, stderr io.Writer) int {
	url, idText, token := getenv(worker.EnvURL), getenv(worker.EnvRunID), getenv(worker.EnvToken)
	id, err := strconv.ParseInt(idText, 10, 64)
	if url == "" || token == "" || err != nil || id <= 0 {
		_, _ = fmt.Fprintf(stderr, "chuck-worker: %s, %s and %s must be set\n", worker.EnvURL, worker.EnvRunID, worker.EnvToken)
		return 2
	}
	home := getenv("HOME")
	if home == "" {
		_, _ = fmt.Fprintln(stderr, "chuck-worker: HOME must be set")
		return 2
	}
	w := newWorker(url, id, token, home, getenv("PATH"), stderr)
	w.browsers = getenv("PLAYWRIGHT_BROWSERS_PATH")
	if os.Geteuid() == 0 {
		w.confine = w.confineRoot
	}
	if err := w.Run(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "chuck-worker: %v\n", err)
		return 1
	}
	return 0
}
