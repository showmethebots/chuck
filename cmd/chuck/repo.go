package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
)

// doctorReader is how `chuck repo doctor` reads GitHub: through gh, as
// whoever is signed in to it. Tests replace it.
var doctorReader doctor.Reader = doctor.GH{}

// runRepo is `chuck repo <subcommand>`.
func runRepo(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	// Caught, so that writing to a pipe someone closed (| head) is an error
	// and not the end of the process, which would skip revoking the sign-in.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	// A closed terminal stops the command as Ctrl-C does, revoke included,
	// unless nohup asked for it to go on.
	if !signal.Ignored(syscall.SIGHUP) {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGHUP)
		defer stop()
	}
	if len(args) > 0 {
		switch args[0] {
		case "add":
			return runRepoAdd(ctx, args[1:], getenv, configDir, stdout, stderr)
		case "new":
			return runRepoNew(ctx, args[1:], getenv, configDir, stdout, stderr)
		case "doctor":
			return runDoctor(ctx, args[1:], getenv, configDir, stdout, stderr)
		case "org-setup":
			return runOrgSetup(ctx, args[1:], getenv, configDir, stdout, stderr)
		}
	}
	_, _ = fmt.Fprintln(stderr, "usage: chuck repo add [flags] owner/repo\n       chuck repo new [flags] owner/name\n       chuck repo doctor [flags] owner/repo\n       chuck repo org-setup [flags] org")
	return 2
}

const doctorUsage = `usage: chuck repo doctor [flags] owner/repo

Reads a repo and says whether it is safe and ready for chuck and its
builders. It changes nothing. It reads through gh, so run it signed in as
a repo admin (gh auth login). Exit status 1 when any check misses.
`

func runDoctor(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chuck repo doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, doctorUsage); fs.PrintDefaults() }
	asJSON := fs.Bool("json", false, "print the report as JSON")
	codeOwner := fs.String("code-owner", "", "GitHub login or org/team CODEOWNERS must name (default: code_owner in config/chuck.yaml)")
	gate := fs.String("gate", "", "merge gate to hold the repo to: owner-reviewed or chuck-gated (default: chuck-gated if the repo requires chuck/loop, else owner-reviewed)")
	appID := fs.Int64("chuck-app-id", 0, "id of chuck's App, the source chuck/loop must come from (default: from config/chuck.yaml, resolved from the environment)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	owner, repo, ok := cutRepo(fs.Arg(0))
	if fs.NArg() != 1 || !ok {
		fs.Usage()
		return 2
	}
	g := doctor.Gate(*gate)
	if g != doctor.GateAuto && g != doctor.GateOwner && g != doctor.GateChuck {
		_, _ = fmt.Fprintf(stderr, "chuck repo doctor: --gate %q: want owner-reviewed or chuck-gated\n", *gate)
		return 2
	}
	cfg, err := checkConfigDir(configDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid config in %s:\n%v\n", configDir, err)
		return 1
	}
	if *codeOwner == "" {
		*codeOwner = cfg.CodeOwner
	}
	if *appID == 0 {
		*appID = chuckAppID(cfg, owner, getenv)
	}
	rep := doctor.Run(ctx, doctorReader, doctor.Options{
		Owner: owner, Repo: repo, CodeOwner: *codeOwner, Gate: g, ChuckAppID: *appID, Chuck: cfg,
	})
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		rep.Text(stdout)
	}
	if rep.Misses() > 0 {
		return 1
	}
	return 0
}

// shown is output a person must have seen before anything is applied: err is
// the first write that failed.
type shown struct {
	w   io.Writer
	err error
}

func (s *shown) Write(b []byte) (int, error) {
	n, err := s.w.Write(b)
	if s.err == nil && err != nil {
		s.err = fmt.Errorf("the output was cut off: %w", err)
	}
	return n, err
}

// cutRepo splits "owner/repo".
func cutRepo(full string) (owner, repo string, ok bool) {
	owner, repo, ok = strings.Cut(full, "/")
	return owner, repo, ok && owner != "" && repo != "" && !strings.Contains(repo, "/")
}

// chuckAppID is the App id config/chuck.yaml lists for owner, resolved
// from the environment; 0 when there is none or it does not resolve.
func chuckAppID(c *config.Chuck, owner string, getenv func(string) string) int64 {
	for _, a := range c.Apps {
		if !strings.EqualFold(a.Owner, owner) {
			continue
		}
		v := a.AppID
		if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
			v = getenv(v[2 : len(v)-1])
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}
