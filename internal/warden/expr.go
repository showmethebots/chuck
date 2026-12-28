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
	pathRe  = regexp.MustCompile(`(?:^|[^a-z0-9_.*-])((?:github|secrets)(?:\.[a-z0-9_*-]+)*)`)
)

// contexts are the github and secrets values an expression reads, each as
// one lower-case dotted path. Expressions ignore case and space, and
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

// safeEvent are the event's fields no outsider can write text into.
var safeEvent = map[string]bool{
	"github.event.number": true, "github.event.action": true, "github.event.before": true, "github.event.after": true,
	"github.event.issue.number": true, "github.event.pull_request.number": true, "github.event.pull_request.draft": true,
	"github.event.pull_request.head.sha": true, "github.event.pull_request.base.sha": true, "github.event.pull_request.merge_commit_sha": true,
	"github.event.comment.id": true, "github.event.review.id": true, "github.event.workflow_run.id": true, "github.event.workflow_run.head_sha": true,
}

// outsiderText are the values in some shell text that someone outside the
// repo may have written: anything of the event but the fields above, the
// PR's branch name, or the whole github context.
func outsiderText(texts []string) []string {
	var out []string
	for _, t := range texts {
		for _, e := range expressions(t) {
			for _, p := range contexts(e) {
				rest, ok := strings.CutPrefix(p, "github")
				if !ok {
					continue
				}
				first, _, _ := strings.Cut(strings.TrimPrefix(rest, "."), ".")
				if first == "" || first == "*" || first == "head_ref" || first == "event" && !safeEvent[p] {
					out = append(out, p)
				}
			}
		}
	}
	return out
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
