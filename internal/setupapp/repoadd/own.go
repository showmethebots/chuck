package repoadd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
)

// What a setup never overwrites (#191): a repo's own CI and code owner rules.

func (p *Plan) note(format string, args ...any) {
	p.Notes = append(p.Notes, fmt.Sprintf(format, args...))
}

// addCI plans chuck's workflow unless the repo has CI of its own under that
// name, or a job of its own that reports the check chuck's gate waits for.
// It refuses the gate when the first is there without the second: nothing
// could ever merge.
func (p *Plan) addCI(ctx context.Context, rd doctor.Reader, base string, f preset.File) error {
	old, exists, err := readFile(ctx, rd, base, f.Path, p.Branch)
	if err != nil {
		return err
	}
	if exists && preset.WroteCI([]byte(old)) {
		return p.add(ctx, rd, base, f, false)
	}

	var dir []struct {
		Path string `json:"path"`
		Type string `json:"type"`
	}
	if err := get(ctx, rd, base+"/contents/"+path.Dir(f.Path)+"?ref="+url.QueryEscape(p.Branch), &dir); err != nil && !notFound(err) {
		return err
	}
	var gate, other []string // workflows with the gate's job, and with another
	for _, e := range dir {
		if ext := path.Ext(e.Path); e.Type != "file" || ext != ".yml" && ext != ".yaml" {
			continue
		}
		content, _, err := readFile(ctx, rd, base, e.Path, p.Branch)
		if err != nil {
			return err
		}
		switch checks := doctor.PullRequestChecks([]byte(content)); {
		case slices.Contains(checks, preset.CIJob):
			gate = append(gate, e.Path)
		case len(checks) > 0:
			other = append(other, e.Path)
		}
	}

	chuckGate := p.GateAfter == GateChuck
	switch {
	case len(gate) > 0:
		p.Kept = append(p.Kept, gate...)
		if exists && !slices.Contains(gate, f.Path) {
			p.Kept = append(p.Kept, f.Path)
		}
		p.options.OwnCI = true
		if chuckGate {
			p.note("The repo's own CI stays. chuck's gate waits for its job named %s and no other, so whatever must pass before a merge belongs in that job.", preset.CIJob)
		}
	case exists && chuckGate:
		return refuse("chuck's gate waits for a check named %s, and the repo's own %s, which a setup never replaces, has no job by that name on pull requests: add one that runs what must pass, then plan again", preset.CIJob, f.Path)
	case exists:
		p.Kept = append(p.Kept, f.Path)
		p.options.OwnCI = true
	default:
		p.Files = append(p.Files, File{Path: f.Path, New: string(f.Data)})
		if len(other) > 0 && chuckGate {
			p.note("chuck's gate waits for the %s job of the new %s and no other: not for %s, which the repo has already.", preset.CIJob, f.Path, strings.Join(other, ", "))
		}
	}
	return nil
}

// addCodeowners plans chuck's code owner rules, with the repo's own kept.
func (p *Plan) addCodeowners(ctx context.Context, rd doctor.Reader, base string, f preset.File) error {
	for _, at := range doctor.CodeownersPaths {
		old, exists, err := readFile(ctx, rd, base, at, p.Branch)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		owner := "@" + strings.TrimPrefix(p.options.CodeOwner, "@")
		k := preset.KeepCodeowners([]byte(old), f.Data)
		if k.Named {
			p.note("The repo's own code owner rules stay, each with %s added: a review by %s is then enough for any of them.", owner, owner)
		}
		if k.Freed {
			p.note("The code owner rule that gives every file to %s goes: with it, chuck could merge nothing.", owner)
		}
		if k.Held {
			p.note("A code owner rule for every file stays, so every pull request still waits for a person. Take the * rule out to let chuck merge.")
		}
		if at != f.Path {
			p.note("GitHub reads %s before %s, so the rules in %s are copied there. The old file then does nothing.", f.Path, at, at)
			p.Files = append(p.Files, File{Path: f.Path, New: string(k.Data)})
		} else if string(k.Data) != old {
			p.Files = append(p.Files, File{Path: f.Path, Exists: true, Old: old, New: string(k.Data)})
		}
		return nil
	}
	p.Files = append(p.Files, File{Path: f.Path, New: string(f.Data)})
	return nil
}

// addLoop plans loop.json, and says what of one the repo has it leaves out:
// the settings a setup does not know, and the risk paths it was not given.
func (p *Plan) addLoop(ctx context.Context, rd doctor.Reader, base string, f preset.File) error {
	n := len(p.Files)
	if err := p.add(ctx, rd, base, f, false); err != nil || len(p.Files) == n {
		return err
	}
	type risk struct {
		Paths []string `json:"risk_paths"`
	}
	var old, now map[string]json.RawMessage
	var had, has risk
	_ = json.Unmarshal([]byte(p.Files[n].Old), &old)
	_ = json.Unmarshal([]byte(p.Files[n].Old), &had)
	if err := errors.Join(json.Unmarshal(f.Data, &now), json.Unmarshal(f.Data, &has)); err != nil {
		return err
	}
	// Both follow the builder the settings name.
	delete(old, "builders")
	delete(old, "labels")
	maps.DeleteFunc(old, func(k string, _ json.RawMessage) bool { _, ok := now[k]; return ok })
	if len(old) > 0 {
		p.note("The repo's %s sets %s, which the new one leaves out.", config.LoopFile, strings.Join(slices.Sorted(maps.Keys(old)), ", "))
	}
	had.Paths = slices.DeleteFunc(had.Paths, func(g string) bool {
		return slices.Contains(has.Paths, g) || slices.Contains(config.AlwaysRisk, g)
	})
	if len(had.Paths) > 0 {
		p.note("These are risk paths now and would not be: %s. Add them to the extra risk paths to keep them.", strings.Join(had.Paths, ", "))
	}
	return nil
}
