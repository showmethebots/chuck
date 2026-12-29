package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

const repoNewUsage = `usage: chuck repo new --stack <stack> [flags] owner/name

Plans a new repo that chuck and a builder can work on from its first commit,
and creates nothing. It signs you in to the chuck-setup App, prints the repo,
its settings, its labels and every file of its one seed commit, and revokes
the sign-in. The owner must be an organization that chuck repo org-setup has
set up. For a repo that has commits already, use chuck repo add.
--apply is not built yet (#145).
`

func runRepoNew(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chuck repo new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, repoNewUsage); fs.PrintDefaults() }
	settings := settingFlags(fs, "required")
	public := fs.Bool("public", false, "make the repo public (default: private)")
	apply := fs.Bool("apply", false, "not built yet (#145)")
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
	if *apply {
		_, _ = fmt.Fprintln(stderr, "chuck repo new: --apply is not built yet (#145)")
		return 2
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
	sc, err := cfg.ResolveSetupApp(getenv)
	if err != nil {
		return fail("%v", err)
	}
	err = newSetupApp(sc).ApplyDevice(ctx, func(c setupapp.DeviceCode) {
		_, _ = fmt.Fprintf(stderr, "Open %s and enter %s\n", c.VerificationURI, c.UserCode)
	}, func(ctx context.Context, client *setupapp.Client) error {
		plan, err := repoadd.BuildNew(ctx, repoadd.Reader(client), cfg, owner, repo, s, *public)
		if err != nil {
			return err
		}
		out := &shown{w: stdout}
		plan.Print(out)
		_, _ = fmt.Fprintln(out, "\nNothing was changed. Run again with --apply to make these changes.\n(--apply is not built yet, #145.)")
		return out.err
	})
	if err != nil {
		return fail("%v", err)
	}
	return 0
}
