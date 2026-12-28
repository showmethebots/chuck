package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

const repoAddUsage = `usage: chuck repo add [flags] owner/repo

Plans the setup of an existing repo for chuck, and changes nothing. It signs
you in to the chuck-setup App (you must be a repo admin), prints doctor's
table for the repo as it is, then every change a setup would make, and
revokes the sign-in. --apply is not built yet (#149): until then, use Apply
on the dashboard's Set up page.
`

// addFlags names the flag behind each setting repoadd.Settings.Check can
// reject, in the order the problems print.
var addFlags = []struct{ field, flag string }{
	{repoadd.FieldStack, "--stack"},
	{repoadd.FieldTest, "--test"},
	{repoadd.FieldBuilder, "--builder"},
	{repoadd.FieldGate, "--gate"},
	{repoadd.FieldRisk, "--risk"},
	{repoadd.FieldDeploy, "--deploy"},
	{repoadd.FieldIntakeModel, "--model-intake"},
	{repoadd.FieldModel, "--model"},
	{repoadd.FieldWIP, "--wip"},
	{repoadd.FieldStale, "--stale"},
}

// oneBuilder is --builder, which a repo has one of at most.
type oneBuilder struct{ name string }

func (b *oneBuilder) String() string { return b.name }

func (b *oneBuilder) Set(v string) error {
	switch {
	case b.name != "":
		return errors.New("a repo has one builder at most: give --builder once")
	case v == "":
		return errors.New("name a builder, or leave --builder out")
	}
	b.name = v
	return nil
}

// repeated is a flag given any number of times.
type repeated []string

func (r *repeated) String() string { return strings.Join(*r, ",") }

func (r *repeated) Set(v string) error {
	*r = append(*r, v)
	return nil
}

func runRepoAdd(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chuck repo add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, repoAddUsage); fs.PrintDefaults() }
	s := repoadd.Defaults()
	var builder oneBuilder
	var risk repeated
	stack := fs.String("stack", "", "stack preset: node, go or static (default: guessed from the repo's files)")
	fs.StringVar(&s.Test, "test", "", "CI test command (default: the stack's)")
	fs.Var(&builder, "builder", "the builder that staffs the repo, from config/chuck.yaml (default: none)")
	fs.StringVar(&s.Gate, "gate", s.Gate, "who merges: chuck or owner")
	fs.Var(&risk, "risk", "risk path added to the stack's; repeatable")
	fs.BoolVar(&s.Deploy, "deploy", false, "deploy and e2e: refused for now")
	fs.StringVar(&s.IntakeModel, "model-intake", s.IntakeModel, "model for intake")
	fs.StringVar(&s.Model, "model", s.Model, "model for every other stage")
	fs.IntVar(&s.WIP, "wip", s.WIP, "issues in progress at once")
	fs.IntVar(&s.StaleHours, "stale", s.StaleHours, "hours before an idle item is stale")
	apply := fs.Bool("apply", false, "not built yet (#149)")
	appID := fs.Int64("chuck-app-id", 0, "id of chuck's App, for doctor (default: from config/chuck.yaml, resolved from the environment)")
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
		_, _ = fmt.Fprintf(stderr, "chuck repo add: "+format+"\n", a...)
		return 1
	}
	if *apply {
		_, _ = fmt.Fprintln(stderr, "chuck repo add: --apply is not built yet (#149): use Apply on the dashboard's Set up page")
		return 2
	}
	s.Stack, s.Builder, s.Risk = preset.Stack(*stack), builder.name, risk
	cfg, err := checkConfigDir(configDir)
	if err != nil {
		return fail("invalid config in %s:\n%v", configDir, err)
	}
	// Everything wrong with the flags, before anyone signs in.
	if problems := s.Check(cfg); len(problems) > 0 {
		for _, f := range addFlags {
			if why, ok := problems[f.field]; ok {
				_, _ = fmt.Fprintf(stderr, "chuck repo add: %s: %s\n", f.flag, why)
			}
		}
		return 2
	}
	if cfg.CodeOwner == "" {
		return fail("config/chuck.yaml names no code_owner")
	}
	if *appID == 0 {
		*appID = chuckAppID(cfg, owner, getenv)
	}
	sc, err := cfg.ResolveSetupApp(getenv)
	if err != nil {
		return fail("%v", err)
	}

	var plan *repoadd.Plan
	var report *doctor.Report
	err = newSetupApp(sc).ApplyDevice(ctx, func(c setupapp.DeviceCode) {
		_, _ = fmt.Fprintf(stderr, "Open %s and enter %s\n", c.VerificationURI, c.UserCode)
	}, func(ctx context.Context, client *setupapp.Client) error {
		rd := repoadd.Reader(client)
		// The plan first: a repo the person cannot see gets neither.
		var err error
		if plan, err = repoadd.Build(ctx, rd, cfg, owner, repo, s); err != nil {
			return err
		}
		report = doctor.Run(ctx, rd, doctor.Options{
			Owner: owner, Repo: repo, CodeOwner: cfg.CodeOwner, ChuckAppID: *appID, Chuck: cfg,
		})
		return nil
	})
	if report != nil {
		_, _ = fmt.Fprintln(stdout, "Before:")
		report.Text(stdout)
		_, _ = fmt.Fprintln(stdout)
		plan.Print(stdout)
		_, _ = fmt.Fprintln(stdout)
		if plan.Changes() {
			_, _ = fmt.Fprintln(stdout, "Nothing was changed. Run again with --apply to make these changes.\n"+
				"(--apply is not built yet, #149: until then, use Apply on the dashboard's Set up page.)")
		} else {
			_, _ = fmt.Fprintln(stdout, "Nothing was changed: the repo is already set up with these settings.")
		}
	}
	if err != nil {
		return fail("%v", err)
	}
	return 0
}
