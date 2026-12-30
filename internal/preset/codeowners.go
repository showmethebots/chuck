package preset

import (
	"slices"
	"strings"
)

// Codeowners is the CODEOWNERS a repo that has rules of its own gets.
type Codeowners struct {
	Data []byte
	// Named says rules of the repo's own were given the code owner as well.
	Named bool
	// Freed says the code owner's own rule over every file is gone, and Held
	// that somebody else's stays, with which chuck can merge nothing itself.
	Freed, Held bool
}

// KeepCodeowners adds the rules of want, as Files writes them, to old, the
// repo's own. The last rule that matches a file wins, so want's go first and
// every rule of old then names the code owner too, which doctor holds a repo
// to: no rule of old is lost, and none takes a file want covers away from the
// code owner. The one rule left out, when want leaves chuck anything to
// merge, is the code owner's own over every file: it is what the owner gate
// writes, and the person setting the repo up has chosen the other.
func KeepCodeowners(old, want []byte) Codeowners {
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
		mine := func(o string) bool { return strings.EqualFold(o, owner) }
		if f[0] == "*" && !all {
			if len(f) == 2 && mine(f[1]) {
				out.Freed = true
				continue
			}
			out.Held = true
		}
		add = slices.DeleteFunc(add, func(p string) bool { return p == f[0] })
		if !slices.ContainsFunc(f[1:], mine) {
			out.Named = true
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
