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
	pathRe  = regexp.MustCompile(`(?:^|[^a-z0-9_.*-])((?:github|secrets|env|inputs|steps|needs)(?:\.[a-z0-9_*-]+)*)`)
)

// contexts are the values an expression reads from the contexts pathRe
// names, each as one lower-case dotted path. Expressions ignore case and space, and
// a['b'] is a.b; an index that is not a plain name reads as "*".
func contexts(expr string) []string {
	e := nameRe.ReplaceAllString(spaceRe.ReplaceAllString(strings.ToLower(expr), ""), ".$1")
	var out []string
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

// outsiderText are the values in some text that someone outside the repo may
// have written: anything of the event but the fields above, the PR's branch
// name, the whole github context, or an env in tainted, which holds one.
func outsiderText(texts []string, tainted map[string]bool) []string {
	var out []string
	for _, t := range texts {
		for _, e := range expressions(t) {
			for _, p := range contexts(e) {
				ctx, rest, _ := strings.Cut(p, ".")
				first, _, _ := strings.Cut(rest, ".")
				switch {
				case ctx == "github" && (first == "" || first == "*" || first == "head_ref" || first == "event" && !safeEvent[p]),
					ctx == "env" && (tainted[first] || len(tainted) > 0 && (first == "" || first == "*")):
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// taintedEnv are the env names, in lower case, that hold an outsider's text
// anywhere in a YAML tree, directly or through another env.
func taintedEnv(tree any) map[string]bool {
	envs := map[string][]string{}
	walkMaps(tree, func(m map[string]any) {
		if env, ok := m["env"].(map[string]any); ok {
			for name, v := range env {
				name = strings.ToLower(name)
				envs[name] = append(envs[name], texts(v)...)
			}
		}
	})
	out := map[string]bool{}
	for grew := true; grew; {
		grew = false
		for name, ts := range envs {
			if !out[name] && len(outsiderText(ts, out)) > 0 {
				out[name], grew = true, true
			}
		}
	}
	return out
}

// handedOver are the values in some shell text that something else computed:
// an input, a step's or a job's output, an env, or the name of the branch it
// runs on, which a builder picks. Whose text they hold cannot be told from
// the file.
func handedOver(texts []string) []string {
	var out []string
	for _, t := range texts {
		for _, e := range expressions(t) {
			for _, p := range contexts(e) {
				ctx, _, _ := strings.Cut(p, ".")
				if ctx != "github" && ctx != "secrets" || p == "github.ref" || p == "github.ref_name" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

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
	for _, t := range texts(v) {
		for _, e := range expressions(t) {
			for _, p := range contexts(e) {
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
	switch t := v.(type) {
	case string:
		return []string{t}
	case map[string]any:
		var out []string
		for k, e := range t {
			out = append(append(out, k), texts(e)...)
		}
		return out
	case []any:
		var out []string
		for _, e := range t {
			out = append(out, texts(e)...)
		}
		return out
	}
	return nil
}
