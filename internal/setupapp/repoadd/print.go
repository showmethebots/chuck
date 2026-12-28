package repoadd

import (
	"fmt"
	"io"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
)

// Print writes every change the plan would make, each file in full.
func (p *Plan) Print(w io.Writer) {
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }
	from := "guessed from the repo's files"
	if p.settings.Stack != "" {
		from = "as asked"
	}
	say("Plan for %s/%s", p.Owner, p.Repo)
	say("Stack: %s (%s)", p.Stack, from)
	say("")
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
	if p.GateBefore == p.GateAfter {
		say("merge-gate: %s (no change)", p.GateAfter)
	} else {
		say("merge-gate: %s -> %s", before, p.GateAfter)
	}
	if len(p.Files) == 0 && len(p.Pins) == 0 {
		say("Setup pull request: none, no file differs")
		return
	}
	say("Setup pull request: %q into %s", p.Title, p.Branch)
	for _, f := range p.Files {
		state := "new file"
		if f.Exists {
			state = "replaces the repo's"
		}
		say("")
		say("----- %s (%s) -----", f.Path, state)
		say("%s", strings.TrimSuffix(f.New, "\n"))
		say("----- end of %s -----", f.Path)
	}
	if len(p.Pins) > 0 {
		say("")
		say("%s also gets, under \"labels\", the ids GitHub gives these labels when they are made: %s",
			config.LoopFile, strings.Join(p.Pins, ", "))
	}
}
