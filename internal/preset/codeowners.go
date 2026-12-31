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
	// Odd is the rules with a # or a backslash in them, as written: GitHub
	// does not say how it reads one, so nothing here goes by their pattern.
	Odd []string
	// Freed says the code owner's own rule over every file is gone, and Held
	// that somebody else's stays, with which chuck can merge nothing itself.
	// Dropped says rules over the paths given as dropped are gone, and Left
	// that they stay because somebody else's rule may cover the same files.
	Freed, Held, Dropped, Left bool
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
// the repo up has chosen the other. The rules above it counted for nothing, so
// want's then take its place, and not the top. And then too the code owner's
// own over a path of dropped, the risk paths this setup takes off the repo's
// list, but only when no rule names anybody else, who could gain the path by it.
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
	wanted := slices.Clone(add)

	theirs := func(owners []string) []string {
		return slices.DeleteFunc(slices.Clone(owners), func(o string) bool { return strings.EqualFold(o, owner) })
	}
	lines := strings.Split(string(old), "\n")
	shared := slices.ContainsFunc(lines, func(l string) bool {
		rule, _ := cutComment(l)
		f := strings.Fields(rule)
		return strings.ContainsAny(rule, `#\`) || len(f) > 1 && len(theirs(f[1:])) > 0
	})

	var kept []string
	at := 0 // where in kept want's rules go
	for _, l := range lines {
		line, cr := strings.CutSuffix(l, "\r")
		rule, comment := cutComment(line)
		f := strings.Fields(rule)
		if len(f) == 0 {
			kept = append(kept, l)
			continue
		}
		if strings.ContainsAny(rule, `#\`) {
			out.Odd = append(out.Odd, strings.TrimSpace(rule))
			f = slices.DeleteFunc(f, func(w string) bool { return !strings.HasPrefix(w, "@") })
			f = append([]string{""}, f...)
		}
		pattern, owners := f[0], f[1:]
		others := theirs(owners)
		every := slices.Contains(everyFile, pattern)
		switch {
		case len(owners) == 0 && pattern == "": // an odd one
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
			at, add = len(kept), slices.Clone(wanted)
			continue
		case !all && strings.HasPrefix(pattern, "/") && slices.Contains(dropped, pattern[1:]):
			if !shared {
				out.Dropped = true
				continue
			}
			out.Left = true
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
	for i := range add {
		add[i] += " " + owner
	}
	if at == len(kept) {
		kept = append(kept, "") // the file ends its last line
	}
	out.Data = []byte(strings.Join(slices.Insert(kept, at, add...), "\n"))
	return out
}

// cutComment splits a line at its comment: a # that starts it or follows a
// space. The comment keeps one space before it.
func cutComment(line string) (rule, comment string) {
	for i := range len(line) {
		if line[i] == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return line[:i], " " + line[i:]
		}
	}
	return line, ""
}
