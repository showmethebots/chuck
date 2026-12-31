package repoadd

import (
	"fmt"
	"io"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/preset"
)

// Print writes every change the plan would make. Each file is printed in full
// except the vendored skills, which are named.
func (p *Plan) Print(w io.Writer) {
	say := func(format string, a ...any) { _, _ = fmt.Fprintln(w, visible(fmt.Sprintf(format, a...))) }
	from := "guessed from the repo's files"
	if p.settings.Stack != "" {
		from = "as asked"
	}
	say("Plan for %s/%s", p.Owner, p.Repo)
	say("Stack: %s (%s)", p.Stack, from)
	say("")
	switch {
	case p.New && p.Exists:
		say("Repo: already there, %s, with no commits", p.Visibility)
	case p.New:
		say("Repo to create: %s, default branch %s", p.Visibility, p.Branch)
	}
	if len(p.Labels) == 0 {
		say("Labels to make: none")
	} else {
		say("Labels to make (%d):", len(p.Labels))
		for _, l := range p.Labels {
			say("  %s", l)
		}
	}
	if p.AutoMergeOn {
		say("Allow auto-merge: already on")
	} else {
		say("Allow auto-merge: turn on")
	}
	before := p.GateBefore
	if before == "" {
		before = "not set"
	}
	if p.New && !p.Exists {
		say("merge-gate: set to %s", p.GateAfter)
	} else if p.GateBefore == p.GateAfter {
		say("merge-gate: %s (no change)", p.GateAfter)
	} else {
		say("merge-gate: %s -> %s", before, p.GateAfter)
	}
	if p.New && p.GateAfter != GateOwner {
		say("  (%s until the seed commit is in: chuck's gate needs checks, which no first commit has)", GateOwner)
	}
	if len(p.Kept) > 0 {
		say("Kept as the repo has them: %s", oneLine(strings.Join(p.Kept, ", ")))
	}
	for _, n := range p.Notes {
		say("Note: %s", n)
	}
	if len(p.Files) == 0 && len(p.Pins) == 0 {
		say("Setup pull request: none, no file differs")
		return
	}
	if p.New {
		say("Seed commit: %q, one commit pushed straight to %s, with no pull request", p.Title, p.Branch)
	} else {
		say("Setup pull request: %q into %s", p.Title, p.Branch)
	}
	state := func(f File) string {
		if f.Exists {
			return "changes the repo's"
		}
		return "new file"
	}
	var skills []File
	for _, f := range p.Files {
		if f.Vendored {
			skills = append(skills, f)
			continue
		}
		say("")
		say("----- %s (%s) -----", f.Path, state(f))
		say("%s", strings.TrimSuffix(f.New, "\n"))
		say("----- end of %s -----", f.Path)
	}
	if len(skills) > 0 {
		say("")
		say("Vendored skills, agent-skills %s, byte for byte as chuck has them (%s holds each sha256):", p.SkillsVersion, preset.SkillsLock)
		for _, f := range skills {
			say("  %s (%s)", f.Path, state(f))
		}
	}
	if len(p.Pins) > 0 {
		say("")
		say("%s also gets, under \"labels\", the ids GitHub gives these labels when they are made: %s",
			config.LoopFile, strings.Join(p.Pins, ", "))
	}
}
