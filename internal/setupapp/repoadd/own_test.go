package repoadd

import (
	"context"
	"errors"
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
		f[base+"/contents/"+p+"?ref=main"] = file(content)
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
	for _, ci := range []string{lintCI, cron, "not: [yaml"} {
		p, err := Build(context.Background(), with(map[string]string{preset.CIFile: ci}), conf(), "acme", "app", Defaults())
		var refused *Refusal
		if p != nil || !errors.As(err, &refused) || !strings.Contains(err.Error(), "a check named ci") {
			t.Errorf("%q: plan %v, err %v", ci, p, err)
		} else if len(err.Error()) > 300 {
			t.Errorf("the page cuts %d characters", len(err.Error()))
		}
	}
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
	f[path] = file(strings.Replace(loop, `"risk_paths": [`, `"deploy": {}, "risk_paths": ["secrets/**", ".claude/**",`, 1))
	s.Builder = ""
	p := build(t, f, s)
	if len(p.Notes) != 2 || !noted(p, "sets deploy, which") || !noted(p, "would not be: secrets/**.") {
		t.Errorf("notes %q", p.Notes)
	}
}
