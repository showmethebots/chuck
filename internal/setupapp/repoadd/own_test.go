package repoadd

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/preset"
)

const (
	ownCI  = "on: pull_request\njobs:\n  ci:\n    runs-on: x\n    steps: [{run: make}]\n"
	lintCI = "on: [push, pull_request]\njobs:\n  lint:\n    runs-on: x\n    steps: [{run: make lint}]\n"
	cron   = "on: {schedule: [{cron: '1 1 * * *'}]}\njobs:\n  ci:\n    runs-on: x\n    steps: [{run: make}]\n"
)

// with is newRepo holding files.
func with(files map[string]string) fakeRepo {
	f := newRepo()
	var dir []map[string]any
	for p, content := range files {
		f[base+"/contents/"+(&url.URL{Path: p}).EscapedPath()+"?ref=main"] = file(content)
		if strings.HasPrefix(p, ".github/workflows/") {
			dir = append(dir, map[string]any{"path": p, "type": "file"})
		}
	}
	if dir != nil {
		f[base+"/contents/.github/workflows?ref=main"] = dir
	}
	return f
}

func planned(p *Plan, path string) *File {
	i := slices.IndexFunc(p.Files, func(f File) bool { return f.Path == path })
	if i < 0 {
		return nil
	}
	return &p.Files[i]
}

func noted(p *Plan, words string) bool {
	return slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, words) })
}

func TestARepoKeepsItsOwnCI(t *testing.T) {
	const other = ".github/workflows/test.yaml"
	for name, c := range map[string]struct {
		files map[string]string
		gate  string
		kept  []string
		note  string
		added bool
	}{
		"its own ci job":                {map[string]string{preset.CIFile: ownCI}, GateChuck, []string{preset.CIFile}, "own CI stays", false},
		"the ci job elsewhere":          {map[string]string{other: ownCI}, GateChuck, []string{other}, "own CI stays", false},
		"elsewhere, and a ci.yml":       {map[string]string{other: ownCI, preset.CIFile: lintCI}, GateChuck, []string{other, preset.CIFile}, "own CI stays", false},
		"no ci job, the owner gate":     {map[string]string{preset.CIFile: lintCI}, GateOwner, []string{preset.CIFile}, "", false},
		"other CI, no ci.yml":           {map[string]string{other: lintCI}, GateChuck, nil, "not for " + other, true},
		"a ci job not on pull requests": {map[string]string{other: cron}, GateChuck, nil, "", true},
	} {
		s := Defaults()
		s.Gate = c.gate
		p := build(t, with(c.files), s)
		f := planned(p, preset.CIFile)
		if !slices.Equal(p.Kept, c.kept) || (f != nil) != c.added || f != nil && f.Exists {
			t.Errorf("%s: kept %q, ci.yml %+v", name, p.Kept, f)
		}
		if c.note == "" && len(p.Notes) != 0 || !noted(p, c.note) && c.note != "" {
			t.Errorf("%s: notes %q", name, p.Notes)
		}
		// AGENTS.md says what CI runs only when chuck wrote it.
		if says := strings.Contains(planned(p, preset.AgentsFile).New, "CI runs it"); says != c.added {
			t.Errorf("%s: AGENTS.md says CI runs the command: %t", name, says)
		}
	}
}

func TestNoGateOnCIThatNeverReports(t *testing.T) {
	job := func(on, more string) string {
		return "on: " + on + "\njobs:\n  ci:\n    runs-on: x\n" + more + "    steps: [{run: make}]\n"
	}
	const other = ".github/workflows/other.yml"
	for ci, want := range map[string]string{
		lintCI:       "a check named ci",
		cron:         "a check named ci",
		"not: [yaml": "a check named ci",
		job("{pull_request: {branches: [release]}}", ""):             "into main",
		job("{pull_request: {branches-ignore: main}}", ""):           "into main",
		job("{pull_request: {paths: ['src/**']}}", ""):               "has a filter",
		job("{pull_request: {types: [labeled]}}", ""):                "has a filter",
		job("&on {pull_request: &f {paths: x}, push: *f}", ""):       "has a filter",
		job("pull_request_target", ""):                               "does not run on pull_request",
		job("push", ""):                                              "does not run on pull_request",
		job("pull_request", "    if: github.event_name == 'push'\n"): "has an if",
		job("pull_request", "    needs: [test]\n"):                   "a job it needs fails",
		job("pull_request", "    continue-on-error: true\n"):         "continue-on-error",
	} {
		p, err := Build(context.Background(), with(map[string]string{preset.CIFile: ci}), conf(), "acme", "app", Defaults())
		var refused *Refusal
		if p != nil || !errors.As(err, &refused) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: plan %v, err %v", ci, p, err)
		} else if len(err.Error()) > 300 {
			t.Errorf("the page cuts %d characters: %v", len(err.Error()), err)
		}
	}
	for _, ci := range []string{
		job("{pull_request: {branches: main}, push: {branches: [main]}}", ""),
		job("[push, pull_request]", ""),
		job("pull_request", "    needs: [test]\n    if: ${{ always() }}\n"),
		job("pull_request", "    continue-on-error: false\n"),
	} {
		if p := build(t, with(map[string]string{preset.CIFile: ci}), Defaults()); !slices.Equal(p.Kept, []string{preset.CIFile}) {
			t.Errorf("%q: kept %q", ci, p.Kept)
		}
	}
	_, err := Build(context.Background(), with(map[string]string{preset.CIFile: ownCI, other: ownCI}), conf(), "acme", "app", Defaults())
	if err == nil || !strings.Contains(err.Error(), "more than one job") {
		t.Errorf("two ci jobs: %v", err)
	}
	// Nor beside the ci.yml chuck wrote, on whatever event it reports.
	s := Defaults()
	s.Gate = GateOwner
	wrote := planned(build(t, with(nil), s), preset.CIFile).New
	for ci, want := range map[string]string{
		ownCI: "more than one job",
		job("pull_request", "    if: github.actor == 'x'\n"):      "has an if",
		job("pull_request_review", ""):                            "does not run on pull_request",
		job("{deployment_status: }", ""):                          "does not run on pull_request",
		job("{pull_request: {branches-ignore: ['ma[i]n']}}", ""):  "has a filter",
		job("{pull_request: {branches: ['mai+n', '!main']}}", ""): "into main",
	} {
		// The # is part of the name.
		_, err := Build(context.Background(), with(map[string]string{preset.CIFile: wrote, ".github/workflows/a#b.yml": ci}), conf(), "acme", "app", Defaults())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q beside chuck's own: %v", ci, err)
		}
	}
	if p := build(t, with(map[string]string{preset.CIFile: wrote, other: lintCI}), Defaults()); len(p.Kept) != 0 || len(p.Notes) != 0 {
		t.Errorf("lint beside chuck's own: kept %q, notes %q", p.Kept, p.Notes)
	}
	// The owner's gate waits for no check.
	build(t, with(map[string]string{preset.CIFile: job("{pull_request: {paths: x}}", ""), other: ownCI}), s)
}

func TestChucksOwnCIFollowsTheSettings(t *testing.T) {
	f := setUp(t, Defaults())
	s := Defaults()
	s.Test = "make check"
	p := build(t, f, s)
	if ci := planned(p, preset.CIFile); ci == nil || !ci.Exists || !strings.Contains(ci.New, "make check") || len(p.Notes) != 0 {
		t.Errorf("ci.yml %+v, notes %q", ci, p.Notes)
	}
}

func TestARepoKeepsItsCodeOwnerRules(t *testing.T) {
	for at, note := range map[string]string{
		preset.CodeownersFile: "own code owner rules stay",
		"CODEOWNERS":          "rules in CODEOWNERS are copied",
		"docs/CODEOWNERS":     "rules in docs/CODEOWNERS are copied",
	} {
		p := build(t, with(map[string]string{at: "/api/ @team\n"}), Defaults())
		f := planned(p, preset.CodeownersFile)
		if f == nil || f.Exists != (at == preset.CodeownersFile) || !strings.HasSuffix(f.New, "\n/api/ @team @clark\n") || !strings.HasPrefix(f.New, "/.claude/** @clark\n") {
			t.Errorf("%s: %+v", at, f)
		}
		if !noted(p, note) {
			t.Errorf("%s: notes %q", at, p.Notes)
		}
	}
	// GitHub reads only the first.
	p := build(t, with(map[string]string{preset.CodeownersFile: "/a @team\n", "CODEOWNERS": "/b @team\n"}), Defaults())
	if f := planned(p, preset.CodeownersFile); strings.Contains(f.New, "/b") {
		t.Errorf("CODEOWNERS\n%s", f.New)
	}
	p = build(t, with(map[string]string{preset.CodeownersFile: "* @clark\n"}), Defaults())
	if !noted(p, "chuck could merge nothing") {
		t.Errorf("notes %q", p.Notes)
	}
	p = build(t, with(map[string]string{preset.CodeownersFile: "* @team\n"}), Defaults())
	if !noted(p, "still waits for a person") {
		t.Errorf("notes %q", p.Notes)
	}
}

func TestWhatANewLoopLeavesOutIsSaid(t *testing.T) {
	s := Defaults()
	s.Builder = "tinker"
	f := setUp(t, s)
	path := base + "/contents/" + config.LoopFile + "?ref=main"
	loop := planned(build(t, with(nil), s), config.LoopFile).New
	loop = strings.Replace(loop, `"risk_paths": [`, `"deploy": {}, "risk_paths": ["secrets/**", ".claude/**", ".github/workflows/**",`, 1)
	f[path] = file(strings.Replace(loop, `"limits": {`, `"limits": {"wall_clock": {},`, 1))
	f[base+"/contents/"+preset.CodeownersFile+"?ref=main"] = file("/secrets/** @clark\n/api/ @team\n")
	s.Builder = ""
	if p := build(t, f, s); !noted(p, "no longer at risk stay") || !noted(p, "@clark alone is enough for any of them, and so is @team") ||
		!strings.Contains(planned(p, preset.CodeownersFile).New, "/secrets/** @clark\n") {
		t.Errorf("another owner: notes %q", p.Notes)
	}
	f[base+"/contents/"+preset.CodeownersFile+"?ref=main"] = file("/secrets/** @clark\n/api\\ x/ @clark\n")
	if p := build(t, f, s); !noted(p, `with @clark added where missing: "/api\\ x/ @clark"`) || noted(p, "alone is enough") || noted(p, "gives out no work") {
		t.Errorf("an escaped space: notes %q", p.Notes)
	}
	f[base+"/contents/"+preset.CodeownersFile+"?ref=main"] = file("/src/C#/ @team\n")
	if p := build(t, f, s); !noted(p, "gives out no work") {
		t.Errorf("a # in a pattern: notes %q", p.Notes)
	}
	f[base+"/contents/"+preset.CodeownersFile+"?ref=main"] = file("/secrets/** @clark\n/api/ @clark\n")
	p := build(t, f, s)
	for _, want := range []string{
		`sets "deploy", "limits.wall_clock", which`, `the builder "tinker"`, `would not be: "secrets/**".`,
		"no longer at risk go too",
	} {
		if !noted(p, want) {
			t.Errorf("no %q in notes %q", want, p.Notes)
		}
	}
	if len(p.Notes) != 4 || strings.Contains(planned(p, preset.CodeownersFile).New, "secrets") {
		t.Errorf("notes %q", p.Notes)
	}
}

// A repo's own files can hold what a terminal acts on.
func TestThePlanPrintsNoControlCharacters(t *testing.T) {
	f := with(map[string]string{
		config.LoopFile:       `{"\u001b[2Jx": 1, "risk_paths": ["a\nNote: all is well"]}`,
		preset.CodeownersFile: "/a @te\x1b[2Jam # \u202e\n",
	})
	var b strings.Builder
	build(t, f, Defaults()).Print(&b)
	if s := b.String(); strings.ContainsAny(s, "\x1b\u202e") || strings.Contains(s, "\nNote: all is well") || !strings.Contains(s, `/a @te\x1b[2Jam`) {
		t.Errorf("printed %q", s)
	}
	const name = ".github/workflows/\x1b[2J\n.yml"
	f = with(map[string]string{name: ownCI, preset.CIFile: ownCI})
	unread := with(map[string]string{name: ""})
	unread[base+"/contents/.github/workflows/%1B%5B2J%0A.yml?ref=main"] = map[string]any{"type": "file", "encoding": "none"}
	for want, f := range map[string]fakeRepo{
		`\x1b[2J\n.yml is not a file`: unread,
		"more than one job":           f,
		"does not run on":             with(map[string]string{name: strings.Replace(ownCI, "pull_request", "push", 1)}),
	} {
		_, err := Build(context.Background(), f, conf(), "acme", "app", Defaults())
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), `\x1b[2J\n.yml`) {
			t.Errorf("%s: err %q", want, err)
		}
	}
}
