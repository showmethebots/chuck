package doctor

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// coRule is one CODEOWNERS line.
type coRule struct {
	line    int
	pattern string
	owners  []string // lowercased, without the leading @
	re      *regexp.Regexp
}

// CodeownersPaths is where GitHub looks for a CODEOWNERS, in order: it reads
// the first one there is.
var CodeownersPaths = []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}

// parseCodeowners reads the rules of a CODEOWNERS file.
func parseCodeowners(data []byte) []coRule {
	var out []coRule
	for i, ln := range strings.Split(string(data), "\n") {
		if j := strings.Index(ln, "#"); j >= 0 {
			ln = ln[:j]
		}
		f := strings.Fields(ln)
		if len(f) == 0 {
			continue
		}
		r := coRule{line: i + 1, pattern: f[0], re: coGlob(f[0])}
		for _, o := range f[1:] {
			r.owners = append(r.owners, strings.ToLower(strings.TrimPrefix(o, "@")))
		}
		out = append(out, r)
	}
	return out
}

// coGlob turns a CODEOWNERS pattern into a regexp on a repo-relative path.
func coGlob(p string) *regexp.Regexp {
	dirOnly := strings.HasSuffix(p, "/")
	body := strings.TrimSuffix(p, "/")
	anchored := strings.HasPrefix(body, "/") || strings.Contains(strings.TrimPrefix(body, "/"), "/")
	body = strings.TrimPrefix(body, "/")
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(body); i++ {
		switch {
		case strings.HasPrefix(body[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(body[i:], "**"):
			b.WriteString(".*")
			i++
		case body[i] == '*':
			b.WriteString("[^/]*")
		case body[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(body[i])))
		}
	}
	last := body[strings.LastIndex(body, "/")+1:]
	switch {
	case dirOnly:
		b.WriteString("/.*")
	case strings.Contains(last, "*"):
		// GitHub: docs/* owns the files directly in docs, not those below it.
	default:
		b.WriteString("(?:/.*)?")
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

// ownersOf is who owns path: the last matching rule wins.
func ownersOf(rules []coRule, path string) []string {
	for i := len(rules) - 1; i >= 0; i-- {
		if rules[i].re.MatchString(path) {
			return rules[i].owners
		}
	}
	return nil
}

// probePath is a path a pattern matches.
func probePath(pattern string) string {
	p := strings.TrimPrefix(pattern, "/")
	p = strings.ReplaceAll(p, "**/", "probe/")
	p = strings.ReplaceAll(p, "**", "probe/x")
	p = strings.ReplaceAll(p, "*", "probe")
	p = strings.ReplaceAll(p, "?", "x")
	if strings.HasSuffix(p, "/") {
		p += "probe"
	}
	return p
}

// gatePaths are the patterns CODEOWNERS must give the code owner.
func (r *run) gatePaths() []string {
	if r.gate == GateChuck {
		return append([]string{".claude/**", ".github/**"}, r.loopRisk()...)
	}
	return []string{"*"}
}

func (r *run) checkCodeowners() {
	const c = "CODEOWNERS"
	owner := strings.ToLower(strings.TrimPrefix(r.opt.CodeOwner, "@"))
	var f fileRead
	where := ""
	for _, loc := range CodeownersPaths {
		if f = r.file(loc); f.err != nil || f.found {
			where = loc
			break
		}
	}
	switch {
	case f.err != nil:
		r.miss(c, readErr(where, f.err), FixWriter)
		return
	case !f.found:
		r.miss(c, "no CODEOWNERS in .github/, the root or docs/", FixWriter)
		return
	}
	rules := parseCodeowners(f.data)

	b, err := r.rd.Get(r.ctx, r.path("/codeowners/errors?ref=%s", url.QueryEscape(r.repo.DefaultBranch)))
	var errs struct {
		Errors []struct {
			Line    int    `json:"line"`
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err == nil {
		err = json.Unmarshal(b, &errs)
	}
	switch {
	case err != nil:
		r.miss(c+" errors", readErr("GitHub's CODEOWNERS check", err), FixWriter)
	case len(errs.Errors) > 0:
		var ls []string
		for _, e := range errs.Errors {
			ls = append(ls, fmt.Sprintf("line %d: %s", e.Line, e.Kind))
		}
		r.miss(c+" errors", where+" has errors: "+strings.Join(ls, ", "), FixWriter)
	default:
		r.pass(c+" errors", where+" has no errors")
	}

	var bad []string
	for _, ru := range rules {
		if !slices.Contains(ru.owners, owner) {
			bad = append(bad, fmt.Sprintf("line %d", ru.line))
		}
	}
	switch {
	case owner == "":
		r.miss(c+" owner", "no code owner given", FixOperator)
	case len(bad) > 0:
		r.miss(c+" owner", "a rule does not name @"+owner+" ("+strings.Join(bad, ", ")+")", FixWriter)
	default:
		r.pass(c+" owner", fmt.Sprintf("%d rules, each naming @%s", len(rules), owner))
	}

	if !r.setsOK {
		return
	}
	gated := r.gatePaths()
	// A CODEOWNERS nobody owns can be edited to drop every other rule.
	if r.gate == GateChuck && !strings.HasPrefix(where, ".github/") {
		gated = append(gated, where)
	}
	var unowned []string
	for _, g := range gated {
		if !slices.Contains(ownersOf(rules, probePath(g)), owner) {
			unowned = append(unowned, g)
		}
	}
	switch {
	case len(unowned) > 0:
		r.miss(c+" gate paths", fmt.Sprintf("the %s gate needs @%s to own %s", r.gate, owner, strings.Join(unowned, ", ")), FixWriter)
	case r.gate == GateChuck && r.loop == nil:
		r.add(c+" gate paths", Review, "the repo's risk_paths are unknown until loop.json passes chuck validate", FixWriter)
	default:
		r.pass(c+" gate paths", fmt.Sprintf("@%s owns %s", owner, strings.Join(gated, ", ")))
	}
}
