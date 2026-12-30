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

Sets an existing repo up for chuck. It signs you in to the chuck-setup App
(you must be a repo admin), prints doctor's table for the repo as it is, then
every change a setup would make, and makes none. With --apply it makes them,
as you: the labels, Allow auto-merge, merge-gate, then one pull request with
the files, which you merge. The sign-in is revoked when it ends.

Running it again does only what is left. If the setup pull request is open, it
links that one, updating it only if the repo or the settings changed since, and
never over a commit someone else added to it. After the merge there is nothing
left, and doctor's table is of the repo as set up.
`

// addFlags names the flag behind each setting repoadd.Settings.CheckNew can
// reject, in the order the problems print.
var addFlags = []struct{ field, flag string }{
	{repoadd.FieldName, "owner/name"},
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

// settingFlags defines the flags of a repo's settings, which add and new
// share, and returns the settings once fs is parsed. stackDefault says what
// happens without --stack.
func settingFlags(fs *flag.FlagSet, stackDefault string) func() repoadd.Settings {
	s := repoadd.Defaults()
	var builder oneBuilder
	var risk repeated
	stack := fs.String("stack", "", "stack preset: "+preset.Choices+" ("+stackDefault+")")
	fs.StringVar(&s.Test, "test", "", "CI test command (default: the stack's)")
	fs.Var(&builder, "builder", "the builder that staffs the repo, from config/chuck.yaml (default: none)")
	fs.StringVar(&s.Gate, "gate", s.Gate, "who merges: chuck or owner")
	fs.Var(&risk, "risk", "risk path added to the stack's; repeatable")
	fs.BoolVar(&s.Deploy, "deploy", false, "deploy and e2e: refused for now")
	fs.StringVar(&s.IntakeModel, "model-intake", s.IntakeModel, "model for intake")
	fs.StringVar(&s.Model, "model", s.Model, "model for every other stage")
	fs.IntVar(&s.WIP, "wip", s.WIP, "issues in progress at once")
	fs.IntVar(&s.StaleHours, "stale", s.StaleHours, "hours before an idle item is stale")
	return func() repoadd.Settings {
		s.Stack, s.Builder, s.Risk = preset.Stack(*stack), builder.name, risk
		return s
	}
}

func appIDFlag(fs *flag.FlagSet) *int64 {
	return fs.Int64("chuck-app-id", 0, "id of chuck's App, for doctor (default: from config/chuck.yaml, resolved from the environment)")
}

// badFlags prints every problem under its flag, and whether there was one.
func badFlags(stderr io.Writer, cmd string, problems repoadd.Problems) bool {
	for _, f := range addFlags {
		if why, ok := problems[f.field]; ok {
			_, _ = fmt.Fprintf(stderr, "%s: %s: %s\n", cmd, f.flag, why)
		}
	}
	return len(problems) > 0
}

func runRepoAdd(ctx context.Context, args []string, getenv func(string) string, configDir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chuck repo add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, repoAddUsage); fs.PrintDefaults() }
	settings := settingFlags(fs, "guessed from the repo's files")
	apply := fs.Bool("apply", false, "make the changes and open the setup pull request")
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
		_, _ = fmt.Fprintf(stderr, "chuck repo add: "+format+"\n", a...)
		return 1
	}
	s := settings()
	cfg, err := checkConfigDir(configDir)
	if err != nil {
		return fail("invalid config in %s:\n%v", configDir, err)
	}
	// Everything wrong with the flags, before anyone signs in.
	if badFlags(stderr, "chuck repo add", s.Check(cfg)) {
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
	err = newSetupApp(sc).ApplyDevice(ctx, func(c setupapp.DeviceCode) {
		_, _ = fmt.Fprintf(stderr, "Open %s and enter %s\n", c.VerificationURI, c.UserCode)
	}, func(ctx context.Context, client *setupapp.Client) error {
		rd := repoadd.Reader(client)
		// The plan first: a repo the person cannot see gets neither.
		plan, err := repoadd.Build(ctx, rd, cfg, owner, repo, s)
		if err != nil {
			return err
		}
		report := doctor.Run(ctx, rd, doctor.Options{
			Owner: owner, Repo: repo, CodeOwner: cfg.CodeOwner, ChuckAppID: *appID, Chuck: cfg,
		})
		heading := "Before:"
		if !plan.Changes() {
			heading = "Now:"
		}
		_, _ = fmt.Fprintln(out, heading)
		report.Text(out)
		_, _ = fmt.Fprintln(out)
		plan.Print(out)
		_, _ = fmt.Fprintln(out)
		switch {
		case out.err != nil:
			return out.err
		case !plan.Changes():
			_, _ = fmt.Fprintln(out, "Nothing to change: the repo is already set up with these settings.")
			return out.err
		case !*apply:
			_, _ = fmt.Fprintln(out, "Nothing was changed. Run again with --apply to make these changes.")
			return out.err
		}
		// Apply plans again, and stops if the repo changed since the print.
		res, err = repoadd.Apply(ctx, rd, client, cfg, plan)
		printApplied(out, res, err == nil)
		return err
	})
	switch {
	case err == nil && out.err != nil:
		// The changes were made, and the person may not have seen the link.
		return fail("applied, but %v\nSetup pull request: %s", out.err, res.PR)
	case err == nil:
		return 0
	case len(res.Steps) == 0:
		return fail("%v", err)
	}
	for _, st := range res.Steps {
		if st.State == repoadd.StepFailed {
			return fail("%s: %v\nRun it again once that is fixed: it does only what is left.", st.Name, err)
		}
	}
	// Every step was done, so what failed is the revoke.
	return fail("%v", err)
}

func printStep(w io.Writer, st repoadd.Step) {
	_, _ = fmt.Fprintf(w, "  %-7s  %s\n", st.State, st.Name)
}

// printApplied says how far an apply got, and ends with the setup pull
// request.
func printApplied(w io.Writer, res repoadd.Result, done bool) {
	switch {
	case len(res.Steps) == 0:
		return
	case res.Unchanged:
		_, _ = fmt.Fprintln(w, "Nothing was changed: the setup pull request is already open.")
	default:
		_, _ = fmt.Fprintln(w, "Applied:")
		for _, st := range res.Steps {
			printStep(w, st)
		}
	}
	if res.Updated {
		_, _ = fmt.Fprintln(w, "The setup pull request was open already: its branch now holds this plan on the latest default branch.")
	}
	if res.PR != "" {
		_, _ = fmt.Fprintf(w, "Setup pull request: %s\n", res.PR)
		if done {
			_, _ = fmt.Fprintln(w, "Merging it is the step left.")
		}
	}
}
