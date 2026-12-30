package preset

import (
	"slices"
	"strings"
)

// Codeowners is the CODEOWNERS a repo that has rules of its own gets.
type Codeowners struct {
	Data []byte
	// Others is who the rules that stay name besides the code owner: GitHub
	// asks for a review by one owner of a file, whichever it is.
	Others []string
	// Bare is the patterns of rules that named no owner, which are gone.
	Bare []string
	// Freed says the code owner's own rule over every file is gone, and Held
	// that somebody else's stays, with which chuck can merge nothing itself.
	// Dropped says rules over the paths given as dropped are gone.
	Freed, Held, Dropped bool
}

// everyFile is the ways to write a rule that matches every file.
var everyFile = []string{"*", "**", "/**", "/**/*", "**/*"}

// KeepCodeowners adds the rules of want, as Files writes them, to old, the
// repo's own. The last valid rule that matches a file wins, so want's go
// first, all of them, and every rule of old then names the code owner too,
// which doctor holds a repo to: none takes a file want covers away from the
// code owner, not even one GitHub cannot read and skips.
//
// Three kinds of rule go. One that names nobody, which would otherwise have
// to name the code owner and mean the opposite: a rule above it counts there
// again. The code owner's own over every file, when want leaves chuck
// anything to merge: it is what the owner gate writes, and the person setting
// the repo up has chosen the other. And the code owner's own over a path of
// dropped, the risk paths this setup takes off the repo's list.
func KeepCodeowners(old, want []byte, dropped []string) Codeowners {
	var out Codeowners
	var owner string
	var add []string
	for _, l := range strings.Split(strings.TrimSpace(string(want)), "\n") {
		pattern, o, _ := strings.Cut(l, " ")
		owner = o
		add = append(add, pattern)
	}
	all := slices.Contains(add, "*")

	var kept []string
	for _, l := range strings.Split(string(old), "\n") {
		line, cr := strings.CutSuffix(l, "\r")
		rule, comment := line, ""
		if i := strings.Index(line, "#"); i >= 0 {
			rule, comment = line[:i], " "+line[i:]
		}
		f := strings.Fields(rule)
		if len(f) == 0 {
			kept = append(kept, l)
			continue
		}
		pattern, owners := f[0], f[1:]
		others := slices.DeleteFunc(slices.Clone(owners), func(o string) bool { return strings.EqualFold(o, owner) })
		every := slices.Contains(everyFile, pattern)
		switch {
		case len(owners) == 0:
			out.Bare = append(out.Bare, pattern)
			continue
		case len(others) > 0:
			for _, o := range others {
				if !slices.Contains(out.Others, o) {
					out.Others = append(out.Others, o)
				}
			}
			out.Held = out.Held || every && !all
		case every && !all:
			out.Freed = true
			continue
		case strings.HasPrefix(pattern, "/") && slices.Contains(dropped, pattern[1:]):
			out.Dropped = true
			continue
		default:
			// The very rule want has: once is enough.
			add = slices.DeleteFunc(add, func(p string) bool { return p == pattern })
		}
		if len(others) == len(owners) {
			l = strings.TrimRight(rule, " \t") + " " + owner + comment
			if cr {
				l += "\r"
			}
		}
		kept = append(kept, l)
	}
	var b strings.Builder
	for _, p := range add {
		b.WriteString(p + " " + owner + "\n")
	}
	b.WriteString(strings.Join(kept, "\n"))
	out.Data = []byte(b.String())
	return out
}
