package repoadd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
)

// What a setup never overwrites (#191): a repo's own CI and code owner rules.

// note adds one line. It can hold names from the repo's own files.
func (p *Plan) note(format string, args ...any) {
	p.Notes = append(p.Notes, oneLine(fmt.Sprintf(format, args...)))
}

// visible is s with whatever a terminal would act on, or not show, written
// out: a repo's own files can hold what would redraw the plan. Line ends and
// tabs stay.
func visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
		}
	}
	return b.String()
}

// oneLine is visible for what must stay on one line.
func oneLine(s string) string {
	return strings.ReplaceAll(visible(s), "\n", `\n`)
}

// quoted is names from a repo's own file, each in quotes.
func quoted(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strconv.Quote(n)
	}
	return strings.Join(out, ", ")
}

// addCI plans chuck's workflow unless the repo has CI of its own under that
// name, or a job of its own that reports the check chuck's gate waits for.
// It refuses the gate when the first is there without the second, so nothing
// could ever merge, and when the second is one the gate cannot wait for.
func (p *Plan) addCI(ctx context.Context, rd doctor.Reader, base string, f preset.File) error {
	old, exists, err := readFile(ctx, rd, base, f.Path, p.Branch)
	if err != nil {
		return err
	}
	wrote := exists && preset.WroteCI([]byte(old))
	chuckGate := p.GateAfter == GateChuck
	var dir []struct {
		Path string `json:"path"`
		Type string `json:"type"`
	}
	if err := get(ctx, rd, base+"/contents/"+path.Dir(f.Path)+"?ref="+url.QueryEscape(p.Branch), &dir); err != nil && !notFound(err) {
		return err
	}
	var gate, other []string // workflows with the gate's job, and with another
	for _, e := range dir {
		if ext := path.Ext(e.Path); e.Type != "file" || ext != ".yml" && ext != ".yaml" || wrote && e.Path == f.Path {
			continue
		}
		content, found, err := readFile(ctx, rd, base, e.Path, p.Branch)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%s: GitHub lists it and has no such file", oneLine(e.Path))
		}
		jobs := doctor.GateJobs([]byte(content), p.Branch, preset.CIJob)
		for _, why := range jobs {
			if chuckGate && why != "" {
				return refuse("chuck's gate waits for a check named %s, but that job in the repo's own %s, which a setup never changes, %s: change or rename it, then plan again", preset.CIJob, e.Path, why)
			}
			gate = append(gate, e.Path)
		}
		if len(jobs) == 0 && len(doctor.PullRequestChecks([]byte(content))) > 0 {
			other = append(other, e.Path)
		}
	}
	if wrote {
		gate = append(gate, f.Path)
	}
	if chuckGate && len(gate) > 1 {
		return refuse("chuck's gate waits for a check named %s, and the repo has more than one job by that name (%s): rename all but one, then plan again", preset.CIJob, strings.Join(gate, ", "))
	}
	if wrote {
		f.Data = preset.KeepPins([]byte(old), f.Data)
		return p.add(ctx, rd, base, f, false)
	}
	gate = slices.Compact(gate)

	switch {
	case len(gate) > 0:
		p.Kept = append(p.Kept, gate...)
		if exists && !slices.Contains(gate, f.Path) {
			p.Kept = append(p.Kept, f.Path)
		}
		p.options.OwnCI = true
		if chuckGate {
			p.note("The repo's own CI stays. chuck's gate waits for its job named %s and no other, so whatever must pass before a merge has to be a step of that job, or make it fail.", preset.CIJob)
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
		k := preset.KeepCodeowners([]byte(old), f.Data, p.riskGone)
		if len(k.Others) > 0 {
			p.options.OtherOwners = true
			p.note("The repo's own code owner rules stay, each with %s added. GitHub asks for one owner's review, so %s alone is enough for any of them, and so is %s for what a rule names them on.", owner, owner, strings.Join(k.Others, " or "))
		}
		if len(k.Odd) > 0 {
			p.note("GitHub does not say how it reads a # or a backslash in a code owner rule. These stay, with %s added where missing: %s. Check them by hand.", owner, quoted(k.Odd))
			if slices.ContainsFunc(k.Odd, func(r string) bool { return strings.Contains(r, "#") }) {
				p.note("chuck's doctor reads a # as the start of a comment, so chuck gives out no work here until no rule has one in its pattern.")
			}
		}
		if len(k.Bare) > 0 {
			p.note("Code owner rules that name nobody go: %s. Files they covered now follow the rules above them.", quoted(k.Bare))
		}
		if k.Freed {
			p.note("The code owner rule that gives every file to %s goes: with it, chuck could merge nothing.", owner)
		}
		if k.Dropped {
			p.note("The code owner rules that gave %s the paths no longer at risk go too.", owner)
		}
		if k.Left {
			p.note("The code owner rules that give %s the paths no longer at risk stay, since somebody else's rule may cover them too. Take them out by hand to let chuck merge there.", owner)
		}
		if k.Held {
			p.note("A code owner rule for every file stays, so every pull request still waits for a person. Take it out to let chuck merge.")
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
// the settings and builders a setup was not given, and the risk paths.
func (p *Plan) addLoop(ctx context.Context, rd doctor.Reader, base string, f preset.File) error {
	n := len(p.Files)
	if err := p.add(ctx, rd, base, f, false); err != nil || len(p.Files) == n {
		return err
	}
	type lists struct {
		Builders []string `json:"builders"`
		Risk     []string `json:"risk_paths"`
	}
	var old, now map[string]json.RawMessage
	var had, has lists
	_ = json.Unmarshal([]byte(p.Files[n].Old), &old)
	_ = json.Unmarshal([]byte(p.Files[n].Old), &had)
	if err := errors.Join(json.Unmarshal(f.Data, &now), json.Unmarshal(f.Data, &has)); err != nil {
		return err
	}
	delete(old, "builders")
	delete(old, "labels") // follow the builder
	if gone := missing(old, now); len(gone) > 0 {
		p.note("The repo's %s sets %s, which the new one leaves out.", config.LoopFile, quoted(gone))
	}
	had.Builders = slices.DeleteFunc(had.Builders, func(b string) bool { return slices.Contains(has.Builders, b) })
	if len(had.Builders) > 0 {
		p.note("The repo's %s names the builder %s, which the new one leaves out.", config.LoopFile, quoted(had.Builders))
	}
	p.riskGone = slices.DeleteFunc(had.Risk, func(g string) bool {
		return slices.Contains(has.Risk, g) || slices.ContainsFunc(config.AlwaysRisk, func(always string) bool {
			return strings.HasPrefix(g, strings.TrimSuffix(always, "**"))
		})
	})
	if len(p.riskGone) > 0 {
		p.note("These are risk paths now and would not be: %s. Add them to the extra risk paths to keep them.", quoted(p.riskGone))
	}
	return nil
}

// missing is the settings of old that now lacks, sorted, with one inside a
// block both have as block.setting.
func missing(old, now map[string]json.RawMessage) []string {
	var gone []string
	for k, v := range old {
		in, ok := now[k]
		if !ok {
			gone = append(gone, k)
			continue
		}
		var a, b map[string]json.RawMessage
		if json.Unmarshal(v, &a) != nil || json.Unmarshal(in, &b) != nil {
			continue
		}
		for s := range a {
			if _, ok := b[s]; !ok {
				gone = append(gone, k+"."+s)
			}
		}
	}
	slices.Sort(gone)
	return gone
}
