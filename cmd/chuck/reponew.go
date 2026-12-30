package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

const repoNewUsage = `usage: chuck repo new --stack <stack> [flags] owner/name

Makes a new repo that chuck and a builder can work on from its first commit.
It signs you in to the chuck-setup App and prints the repo, its settings, its
labels and every file of its one seed commit, and creates nothing. With
--apply it then creates the repo, as you, and ends with doctor's table for it:
exit status 1 when any check misses. The sign-in is revoked when it ends.

The owner must be an organization that chuck repo org-setup has set up. If a
step fails before the seed commit is in, running it again does what is left.
For a repo that has commits already, use chuck repo add.
`

func runRepoNew(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chuck repo new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, repoNewUsage); fs.PrintDefaults() }
	settings := settingFlags(fs, "required")
	public := fs.Bool("public", false, "make the repo public (default: private)")
	apply := fs.Bool("apply", false, "create the repo")
	appID := appIDFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// flag stops at the repo, so a flag after it would be silently ignored.
	owner, repo, ok := cutRepo(fs.Arg(0))
	if fs.NArg() != 1 || !ok {
		fs.Usage()
		return 2
	}
	fail := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "chuck repo new: "+format+"\n", a...)
		return 1
	}
	s := settings()
	cfg, err := checkConfigDir(configDir)
	if err != nil {
		return fail("invalid config in %s:\n%v", configDir, err)
	}
	// Everything wrong with the flags, before anyone signs in.
	if badFlags(stderr, "chuck repo new", s.CheckNew(cfg, repo)) {
		return 2
	}
	if *appID == 0 {
		*appID = chuckAppID(cfg, owner, getenv)
	}
	sc, err := cfg.ResolveSetupApp(getenv)
	if err != nil {
		return fail("%v", err)
	}
	out := &shown{w: stdout}
	var res repoadd.Result
	misses := 0
	err = newSetupApp(sc).ApplyDevice(ctx, func(c setupapp.DeviceCode) {
		_, _ = fmt.Fprintf(stderr, "Open %s and enter %s\n", c.VerificationURI, c.UserCode)
	}, func(ctx context.Context, client *setupapp.Client) error {
		rd := repoadd.Reader(client)
		plan, err := repoadd.BuildNew(ctx, rd, cfg, owner, repo, s, *public)
		if err != nil {
			return err
		}
		plan.Print(out)
		_, _ = fmt.Fprintln(out)
		switch {
		case out.err != nil:
			return out.err
		case !*apply:
			_, _ = fmt.Fprintln(out, "Nothing was changed. Run again with --apply to make these changes.")
			return out.err
		}
		// ApplyNew plans again, and stops if the repo changed since the print.
		res, err = repoadd.ApplyNew(ctx, rd, client, cfg, plan, func(st repoadd.Step) { printStep(out, st) })
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "The repo: %s\n\n", repoURL(owner, repo))
		report := doctor.Run(ctx, rd, doctor.Options{
			Owner: owner, Repo: repo, CodeOwner: cfg.CodeOwner, ChuckAppID: *appID, Chuck: cfg,
		})
		report.Text(out)
		misses = report.Misses()
		return nil
	})
	if err != nil {
		for _, st := range res.Steps {
			if st.State != repoadd.StepFailed {
				continue
			}
			next := "What is marked done was made. Run the same command again once that is fixed: it does only what is left."
			if res.Seeded {
				next = "The repo is made, with its seed commit: " + repoURL(owner, repo) +
					"\nOnce that is fixed, chuck repo add --apply with the same settings does only what is left."
			}
			return fail("%s: %v\n%s", st.Name, err, next)
		}
		if res.Seeded {
			// Every step was done, so what failed is the revoke.
			return fail("the repo is made, but %v", err)
		}
		return fail("%v", err)
	}
	switch {
	case out.err != nil && *apply:
		return fail("the repo is made, but %v\nThe repo: %s", out.err, repoURL(owner, repo))
	case misses == 1:
		return fail("the repo is made, but doctor has 1 miss")
	case misses > 1:
		return fail("the repo is made, but doctor has %d misses", misses)
	}
	return 0
}

func repoURL(owner, repo string) string { return "https://github.com/" + owner + "/" + repo }
