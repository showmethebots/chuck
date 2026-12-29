package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/orgsetup"
)

// newSetupApp is the chuck-setup App. Tests point it at a fake GitHub.
var newSetupApp = func(c config.SetupApp) *setupapp.App {
	return &setupapp.App{ClientID: c.ClientID, ClientSecret: c.ClientSecret}
}

const orgSetupUsage = `usage: chuck repo org-setup [flags] org

One-time setup of an org, so that the custom property merge-gate picks each
repo's gate: owner (the default) keeps the owner-reviewed ruleset, chuck
moves it to the "chuck gate" ruleset.

It signs you in to the chuck-setup App (you must be an org owner), prints
every change and makes none. With --apply it makes them, after saving what
they replace, and runs doctor on each repo whose rules changed (through gh).
The sign-in is revoked when it ends.

Give the same --ci-job on every run. A later run with another name requires
both checks until you remove the old one from the ruleset.
`

func runOrgSetup(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chuck repo org-setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, orgSetupUsage); fs.PrintDefaults() }
	apply := fs.Bool("apply", false, "make the changes")
	codeOwner := fs.String("code-owner", "", "GitHub login CODEOWNERS must name, for doctor (required with --apply)")
	appID := fs.Int64("chuck-app-id", 0, "id of chuck's App, the source chuck/loop must come from (default: from config/chuck.yaml, resolved from the environment)")
	ciJob := fs.String("ci-job", "ci", "name of the CI job a chuck-gated repo must pass")
	ownerRuleset := fs.Int64("owner-ruleset", 0, "id of the owner-reviewed org ruleset (default: the one with its rules)")
	stateDir := fs.String("state-dir", ".", "directory to save the before-state in")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	org := fs.Arg(0)
	// flag stops at the org, so a flag after it would be silently ignored.
	if fs.NArg() != 1 || org == "" {
		fs.Usage()
		return 2
	}
	if *apply && *codeOwner == "" {
		_, _ = fmt.Fprintln(stderr, "chuck repo org-setup: --code-owner is required with --apply")
		return 2
	}
	fail := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "chuck repo org-setup: "+format+"\n", a...)
		return 1
	}
	cfg, err := checkConfigDir(configDir)
	if err != nil {
		return fail("invalid config in %s:\n%v", configDir, err)
	}
	if *appID == 0 {
		*appID = chuckAppID(cfg, org, getenv)
	}
	if *appID <= 0 {
		return fail("chuck's App id is not known: pass --chuck-app-id")
	}
	sc, err := cfg.ResolveSetupApp(getenv)
	if err != nil {
		return fail("%v", err)
	}

	out := &shown{w: stdout}
	var plan *orgsetup.Plan
	var changed []string
	err = newSetupApp(sc).ApplyDevice(ctx, func(c setupapp.DeviceCode) {
		_, _ = fmt.Fprintf(stderr, "Open %s and enter %s\n", c.VerificationURI, c.UserCode)
	}, func(ctx context.Context, client *setupapp.Client) error {
		var err error
		plan, err = orgsetup.Read(ctx, client, orgsetup.Options{
			Org: org, ChuckAppID: *appID, CIJob: *ciJob, OwnerRuleset: *ownerRuleset,
		})
		if err != nil {
			return err
		}
		plan.Print(out)
		if out.err != nil || !*apply {
			return out.err
		}
		changed, err = plan.Apply(ctx, client, func(b []byte) error {
			return saveState(stdout, *stateDir, org, b)
		}, stdout)
		return err
	})

	// Doctor runs even after a failure part way: what changed, changed.
	misses := 0
	for _, full := range changed {
		owner, repo, _ := cutRepo(full)
		rep := doctor.Run(ctx, doctorReader, doctor.Options{
			Owner: owner, Repo: repo, CodeOwner: *codeOwner, ChuckAppID: *appID, Chuck: cfg,
		})
		_, _ = fmt.Fprintln(stdout)
		rep.Text(stdout)
		misses += rep.Misses()
	}
	switch {
	case errors.Is(err, setupapp.ErrNotRevoked):
		return fail("%v", err)
	case err != nil:
		return fail("%v\nRun it again once that is fixed: it changes only what is left.", err)
	case !*apply && len(plan.Changes) > 0:
		_, _ = fmt.Fprintln(stdout, "Nothing was changed. Run again with --apply to make these changes.")
	case misses > 0:
		return fail("set up, but doctor found %d misses in the repos whose rules changed", misses)
	}
	return 0
}

// saveState writes the before-state to a new file in dir.
func saveState(stdout io.Writer, dir, org string, b []byte) error {
	// The org is named by GitHub having answered for it, so it is one path
	// segment; Base keeps it one whatever happens.
	name := filepath.Join(dir, fmt.Sprintf("chuck-org-setup-%s-%s.json", filepath.Base(org), time.Now().UTC().Format("20060102T150405Z")))
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "before-state saved to %s\n", name)
	return nil
}
