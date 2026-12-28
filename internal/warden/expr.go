package warden

import (
	"regexp"
	"slices"
	"strings"
)

// expressions are the GitHub expressions in a string, without their braces.
// Braces inside a quoted string do not end one.
func expressions(s string) []string {
	var out []string
	for {
		i := strings.Index(s, "${{")
		if i < 0 {
			return out
		}
		s = s[i+3:]
		end, quoted := len(s), false
		for j := 0; j < len(s); j++ {
			if s[j] == '\'' {
				quoted = !quoted
			} else if !quoted && strings.HasPrefix(s[j:], "}}") {
				end = j
				break
			}
		}
		out = append(out, s[:end])
		s = s[end:]
	}
}

var (
	spaceRe = regexp.MustCompile(`\s+`)
	nameRe  = regexp.MustCompile(`\['([^'\]]*)'\]`)
	indexRe = regexp.MustCompile(`\[[^\[\]]*\]`)
	pathRe  = regexp.MustCompile(`(?:^|[^a-z0-9_.*-])((?:github|secrets|env|matrix|inputs|steps|needs)(?:\.[a-z0-9_*-]+)*)`)
)

// maxNested bounds how deep an expression's indexes nest.
const maxNested = 20

func nested(e string) (deepest int) {
	n := 0
	for i := range len(e) {
		switch e[i] {
		case '[':
			n++
			deepest = max(deepest, n)
		case ']':
			n = max(n-1, 0) // one that closes nothing hides nothing
		}
	}
	return deepest
}

// contexts are the values an expression reads from the contexts pathRe
// names, each as one lower-case dotted path. Expressions ignore case and space, and
// a['b'] is a.b; an index that is not a plain name reads as "*".
func contexts(expr string) []string {
	e := nameRe.ReplaceAllString(spaceRe.ReplaceAllString(strings.ToLower(expr), ""), ".$1")
	var out []string
	if nested(e) > maxNested { // no real one is: take it to read everything
		return []string{"github", "secrets"}
	}
	for indexRe.MatchString(e) {
		for _, in := range indexRe.FindAllString(e, -1) {
			out = append(out, contexts(in[1:len(in)-1])...)
		}
		e = indexRe.ReplaceAllString(e, ".*")
	}
	for _, m := range pathRe.FindAllStringSubmatch(e, -1) {
		out = append(out, m[1])
	}
	return out
}

// safeEvent are the event's fields no outsider can write text into. The
// event's action is not one: for repository_dispatch the caller types it.
var safeEvent = map[string]bool{
	"github.event.number": true, "github.event.before": true, "github.event.after": true,
	"github.event.issue.number": true, "github.event.pull_request.number": true, "github.event.pull_request.draft": true,
	"github.event.pull_request.head.sha": true, "github.event.pull_request.base.sha": true, "github.event.pull_request.merge_commit_sha": true,
	"github.event.comment.id": true, "github.event.review.id": true, "github.event.workflow_run.id": true, "github.event.workflow_run.head_sha": true,
}

// reads are the values the expressions in some text read.
func reads(texts []string) []string {
	var out []string
	for _, t := range texts {
		for _, e := range expressions(t) {
			out = append(out, contexts(e)...)
		}
	}
	return out
}

// outsider says whether someone outside the repo may have written a value:
// anything of the event but the fields above, the PR's branch name, or the
// whole github context.
func outsider(p string) bool {
	ctx, rest, _ := strings.Cut(p, ".")
	first, _, _ := strings.Cut(rest, ".")
	return ctx == "github" && (first == "" || first == "*" || first == "head_ref" || first == "event" && !safeEvent[p])
}

// held is a value of the env or matrix context as "env.name", or "env.*"
// when all of them are read or the name is computed; "" for any other value.
func held(p string) string {
	ctx, rest, _ := strings.Cut(p, ".")
	if ctx != "env" && ctx != "matrix" {
		return ""
	}
	first, _, _ := strings.Cut(rest, ".")
	if first == "" {
		first = "*"
	}
	return ctx + "." + first
}

// outsiderText are the values in some text that an outsider may have
// written, directly or through an env or a matrix in tainted.
func outsiderText(texts []string, tainted map[string]bool) []string {
	return slices.DeleteFunc(reads(texts), func(p string) bool {
		h := held(p)
		ctx, _, _ := strings.Cut(h, ".")
		return !outsider(p) && !tainted[h] && !tainted[ctx+".?"]
	})
}

// taint finds the envs and matrix values of a YAML tree that hold an
// outsider's text, directly or through one another. They are named as held
// names what is read: "env.*" is there when any env is, and "env.?" when one
// whose name is computed is, so it may be any of them. Each is followed
// once, however long the chain.
func taint(tree any) map[string]bool {
	out := map[string]bool{}
	var next []string
	mark := func(n string) {
		if !out[n] {
			out[n] = true
			next = append(next, n)
		}
	}
	readers := map[string][]string{} // a value, and what is made from it
	hold := func(ctx, name string, v any) {
		n := ctx + "." + strings.ToLower(name)
		if strings.Contains(name, "${{") {
			n = ctx + ".?"
		}
		for _, p := range reads(append(texts(v), name)) {
			if outsider(p) {
				mark(n)
			} else if h := held(p); h != "" {
				readers[h] = append(readers[h], n)
			}
		}
	}
	holdAll := func(ctx string, v any) {
		if m, ok := v.(map[string]any); ok {
			for name, e := range m {
				hold(ctx, name, e)
			}
		} else {
			hold(ctx, "${{", v) // the whole of it is computed
		}
	}
	walkMaps(tree, func(m map[string]any) {
		if v, ok := m["env"]; ok {
			holdAll("env", v)
		}
		if v, ok := m["matrix"]; ok {
			holdAll("matrix", v)
			if mm, ok := v.(map[string]any); ok {
				if more, ok := mm["include"].([]any); ok {
					for _, e := range more {
						holdAll("matrix", e)
					}
				} else {
					holdAll("matrix", mm["include"])
				}
			}
		}
	})
	for len(next) > 0 {
		n := next[len(next)-1]
		next = next[:len(next)-1]
		for _, r := range readers[n] {
			mark(r)
		}
		ctx, name, _ := strings.Cut(n, ".")
		if name != "*" {
			mark(ctx + ".*")
		}
		if name == "?" {
			for h, rs := range readers {
				if strings.HasPrefix(h, ctx+".") {
					for _, r := range rs {
						mark(r)
					}
				}
			}
		}
	}
	return out
}

// handedOver are the values in some shell text that something else computed:
// an input, a step's or a job's output, an env, a matrix value, or the name
// of the branch it runs on, which a builder picks. Whose text they hold
// cannot be told from the file.
func handedOver(texts []string) []string {
	return slices.DeleteFunc(reads(texts), func(p string) bool {
		ctx, _, _ := strings.Cut(p, ".")
		return ctx == "secrets" || ctx == "github" && !branchName[p]
	})
}

// branchName are the github values that hold the name of a branch other
// than the PR's own, which outsider has.
var branchName = map[string]bool{"github.ref": true, "github.ref_name": true, "github.base_ref": true, "github.workflow_ref": true}

func walkMaps(v any, f func(map[string]any)) {
	switch t := v.(type) {
	case map[string]any:
		f(t)
		for _, e := range t {
			walkMaps(e, f)
		}
	case []any:
		for _, e := range t {
			walkMaps(e, f)
		}
	}
}

// secretNames are the secrets a YAML tree reads, in capitals; reading them
// all at once, or by a name that is computed, counts as "every secret".
// GITHUB_TOKEN is the job's own token, which permissions already limit.
func secretNames(v any) []string {
	var out []string
	for _, p := range reads(texts(v)) {
		name, ok := strings.CutPrefix(p, "secrets")
		if !ok {
			continue
		}
		name, _, _ = strings.Cut(strings.TrimPrefix(name, "."), ".")
		switch name {
		case "", "*":
			out = append(out, "every secret")
		case "github_token":
		default:
			out = append(out, strings.ToUpper(name))
		}
	}
	if slices.Contains(values(v, "secrets"), "inherit") {
		out = append(out, "every secret")
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// texts are every string in a YAML tree, keys included.
func texts(v any) []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case map[string]any:
			for k, e := range t {
				out = append(out, k)
				walk(e)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	return out
}
