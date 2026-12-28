package warden

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// flow is a workflow file as the rules read it.
type flow struct {
	on    map[string]any
	perms any // nil when the key is absent
	has   bool
	jobs  map[string]map[string]any
	tree  map[string]any
}

// parseYAML reads one YAML document as a map; duplicate keys, a second
// document or anything but a map is an error.
func parseYAML(b []byte) (map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one document")
	}
	return m, nil
}

func parseFlow(b []byte) (*flow, error) {
	m, err := parseYAML(b)
	if err != nil {
		return nil, err
	}
	f := &flow{tree: m, on: map[string]any{}, jobs: map[string]map[string]any{}}
	switch on := m["on"].(type) {
	case string:
		f.on[on] = nil
	case []any:
		for _, e := range on {
			f.on[fmt.Sprint(e)] = nil
		}
	case map[string]any:
		f.on = on
	default:
		return nil, errors.New("no triggers")
	}
	f.perms, f.has = m["permissions"], hasKey(m, "permissions")
	jobs, ok := m["jobs"].(map[string]any)
	if !ok {
		return nil, errors.New("no jobs")
	}
	for id, j := range jobs {
		jm, ok := j.(map[string]any)
		if !ok {
			return nil, errors.New("a job that is not a map")
		}
		f.jobs[id] = jm
	}
	return f, nil
}

func hasKey(m map[string]any, k string) bool { _, ok := m[k]; return ok }

// outsideTriggers run the default branch's workflow, with its secrets, on
// an event someone outside it can cause.
var outsideTriggers = map[string]bool{"pull_request_target": true, "workflow_run": true,
	"issue_comment": true, "repository_dispatch": true}

var (
	// exprRe is a GitHub expression; secretRe a use of the secrets context
	// in one: by name, by index, or whole.
	exprRe   = regexp.MustCompile(`(?s)\$\{\{.*?\}\}`)
	secretRe = regexp.MustCompile(`(?i)\bsecrets\s*(?:\.\s*([A-Za-z_][A-Za-z0-9_-]*)|.)`)
	// eventText is text whoever opens or comments on a PR writes. In a
	// run step it is a shell command of theirs.
	eventText = regexp.MustCompile(`github\s*\.\s*(head_ref|event\s*\.\s*(client_payload|inputs|[a-z_]+(\s*\.\s*[a-z_]+)*\s*\.\s*(title|body|message|ref|label|name|email|default_branch|page_name)))`)
	swallow   = regexp.MustCompile(`\|\|\s*(true|:|exit\s+0|echo)|\bset\s+\+e|--passWithNoTests|--pass-with-no-tests|--no-verify|\bexit\s+0\b`)
	pinnedRe  = regexp.MustCompile(`@[0-9a-f]{40}$`)
	digestRe  = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
)

func (k *check) workflow(f File) {
	if f.HeadMissing {
		k.add(Ask, "a workflow is deleted: does another still run every check it ran?", "", f.Path)
		return
	}
	head, err := parseFlow(f.Head)
	if err != nil {
		k.add(Unread, "a workflow chuck cannot parse", "", f.Path)
		return
	}
	base := &flow{on: map[string]any{}, jobs: map[string]map[string]any{}}
	isNew := f.BaseMissing
	if !isNew {
		if base, err = parseFlow(f.Base); err != nil {
			// Nothing to compare with, so everything in it is new.
			base, isNew = &flow{on: map[string]any{}, jobs: map[string]map[string]any{}}, true
			k.add(Ask, "the workflow did not parse before this change", "", f.Path)
		}
	}
	k.triggers(f.Path, base, head, isNew)
	k.permissions(f.Path, base, head, isNew)
	for _, id := range slices.Sorted(maps.Keys(base.jobs)) {
		if head.jobs[id] == nil {
			k.add(Ask, "a job is gone or renamed: does another still run its checks?", id, f.Path)
			continue
		}
		k.job(f.Path, id, base.jobs[id], head.jobs[id])
	}
	for _, id := range slices.Sorted(maps.Keys(head.jobs)) {
		if base.jobs[id] == nil && !isNew && lenient(head.jobs[id]) {
			k.add(Ask, "a new job may fail without failing the run", id, f.Path)
		}
	}
	k.commands(f.Path, base.tree, head.tree)
}

// action is a composite action: the same commands and pins as a workflow.
func (k *check) action(f File) {
	if f.HeadMissing {
		k.add(Ask, "a local action is deleted", "", f.Path)
		return
	}
	head, err := parseYAML(f.Head)
	if err != nil {
		k.add(Unread, "an action chuck cannot parse", "", f.Path)
		return
	}
	var base map[string]any
	if !f.BaseMissing {
		base, _ = parseYAML(f.Base)
	}
	k.commands(f.Path, base, head)
	if !f.BaseMissing {
		k.add(Ask, "a local action changed: does every check it ran still run, and still fail the job?", "", f.Path)
	}
}

func (k *check) triggers(path string, base, head *flow, isNew bool) {
	for _, t := range slices.Sorted(maps.Keys(head.on)) {
		cfg, had := base.on[t]
		switch {
		case !had && outsideTriggers[t]:
			k.add(Refuse, "a trigger that runs with the repo's secrets on an outsider's event", t, path)
		case !had && !isNew:
			k.add(Ask, "a workflow gains a trigger", t, path)
		case had && canon(cfg) != canon(head.on[t]):
			k.add(Ask, "a trigger's filters change: does it still run on every change it did?", t, path)
		}
	}
	for _, t := range slices.Sorted(maps.Keys(base.on)) {
		if _, still := head.on[t]; !still {
			k.add(Ask, "a workflow stops running on an event", t, path)
		}
	}
}

// Permission levels.
const (
	permNone = iota
	permRead
	permWrite
)

// grants is a permissions value as scope to level, "*" for every scope.
func grants(v any) map[string]int {
	level := func(s string) int {
		switch s {
		case "none":
			return permNone
		case "read", "read-all":
			return permRead
		}
		return permWrite // "write", "write-all", or a word chuck does not know
	}
	out := map[string]int{}
	switch p := v.(type) {
	case nil: // `permissions:` with nothing, or {}: none
	case map[string]any:
		for s, l := range p {
			out[s] = level(fmt.Sprint(l))
		}
	default:
		out["*"] = level(fmt.Sprint(p))
	}
	return out
}

// jobPerms is a job's own permissions, or the workflow's; ok is false when
// neither says, which leaves the repo's default.
func (f *flow) jobPerms(id string) (map[string]int, bool) {
	if j := f.jobs[id]; j != nil && hasKey(j, "permissions") {
		return grants(j["permissions"]), true
	}
	if f.has {
		return grants(f.perms), true
	}
	return nil, false
}

func (k *check) permissions(path string, base, head *flow, isNew bool) {
	for _, id := range slices.Sorted(maps.Keys(head.jobs)) {
		now, said := head.jobPerms(id)
		was, saidBefore := base.jobPerms(id)
		if !said {
			if isNew || saidBefore {
				k.add(Person, "a job runs with the repo's default token instead of a stated one", id, path)
			}
			continue
		}
		if !saidBefore && !isNew && base.jobs[id] != nil {
			// It ran with the repo's default, which chuck cannot read here.
			for _, s := range slices.Sorted(maps.Keys(now)) {
				if now[s] == permWrite {
					k.add(Ask, "a job states a write permission it had, if at all, only by default", id+": "+s, path)
				}
			}
			continue
		}
		for _, s := range slices.Sorted(maps.Keys(now)) {
			if now[s] > max(was[s], was["*"]) && (now[s] == permWrite || saidBefore) {
				k.add(Person, "a job's token can do more than before", id+": "+s, path)
			}
		}
	}
}

func truthy(v any) bool { return v != nil && v != false && v != "false" }

func lenient(job map[string]any) bool {
	return truthy(job["continue-on-error"]) || slices.ContainsFunc(steps(job), func(s map[string]any) bool { return truthy(s["continue-on-error"]) })
}

func steps(job map[string]any) []map[string]any {
	list, _ := job["steps"].([]any)
	var out []map[string]any
	for _, s := range list {
		if m, ok := s.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// stepKey names a step across versions: its id, name, action or command.
func stepKey(s map[string]any) string {
	for _, k := range []string{"id", "name"} {
		if v, ok := s[k].(string); ok {
			return k + ":" + v
		}
	}
	if u, ok := s["uses"].(string); ok {
		name, _, _ := strings.Cut(u, "@")
		return "uses:" + name
	}
	return "run:" + fmt.Sprint(s["run"])
}

func (k *check) job(path, id string, was, now map[string]any) {
	if truthy(now["continue-on-error"]) && !truthy(was["continue-on-error"]) {
		k.add(Refuse, "a job may now fail without failing the run", id, path)
	}
	if hasKey(was, "environment") && canon(was["environment"]) != canon(now["environment"]) {
		if !hasKey(now, "environment") {
			k.add(Refuse, "a job drops its environment, and the protection that comes with it", id, path)
		} else {
			k.add(Ask, "a job moves to another environment", id, path)
		}
	}
	for _, c := range []struct{ key, rule string }{
		{"if", "a job's condition changes: does it still run whenever it did?"},
		{"needs", "a job no longer waits for the same jobs"},
		{"runs-on", "a job runs on a different machine"},
		{"strategy", "a job's matrix changes: does it still cover what it did?"},
		{"uses", "a job calls a different workflow"},
	} {
		if canon(was[c.key]) != canon(now[c.key]) {
			k.add(Ask, c.rule, id, path)
		}
	}
	after, left := map[string]map[string]any{}, map[string]int{}
	for _, s := range steps(now) {
		after[stepKey(s)] = s
		left[canon(s)]++
	}
	changed := false
	for _, s := range steps(was) {
		if n := after[stepKey(s)]; n != nil && truthy(n["continue-on-error"]) && !truthy(s["continue-on-error"]) {
			k.add(Refuse, "a step may now fail without failing the job", id, path)
		}
		if c := canon(s); left[c] > 0 {
			left[c]--
		} else {
			changed = true
		}
	}
	if changed {
		k.add(Ask, "steps of a job are changed or gone: does every check they made still run, and still fail the job?", id, path)
	}
}

// commands compares every `uses` and `run`, wherever they are.
func (k *check) commands(path string, base, head map[string]any) {
	baseUses, headUses := values(base, "uses"), values(head, "uses")
	for _, u := range headUses {
		if slices.Contains(baseUses, u) || strings.HasPrefix(u, "./") {
			continue
		}
		if !pinnedRe.MatchString(u) && !digestRe.MatchString(u) {
			k.add(Refuse, "an action not pinned to a full commit", u, path)
			continue
		}
		k.add(Ask, "an action is new, or pinned to a different commit", u, path)
	}
	baseText, headText := canon(base), canon(head)
	for _, s := range newMatches(baseText, headText, secretNames) {
		k.add(Person, "a workflow reads a secret it did not", s, path)
	}
	was, now := strings.Join(values(base, "run"), "\n"), strings.Join(values(head, "run"), "\n")
	if len(eventText.FindAllString(now, -1)) > len(eventText.FindAllString(was, -1)) {
		k.add(Refuse, "text an outsider writes goes into a shell command", "", path)
	}
	if len(swallow.FindAllString(now, -1)) > len(swallow.FindAllString(was, -1)) {
		k.add(Ask, "a command's failure may be ignored", "", path)
	}
}

// secretNames are the secrets a workflow's text names; reading them all at
// once counts as its own name. GITHUB_TOKEN is the job's own token, which
// permissions already limit.
func secretNames(text string) []string {
	var out []string
	for _, e := range exprRe.FindAllString(text, -1) {
		for _, m := range secretRe.FindAllStringSubmatch(e, -1) {
			switch {
			case m[1] == "":
				out = append(out, "every secret")
			case !strings.EqualFold(m[1], "GITHUB_TOKEN"):
				out = append(out, m[1])
			}
		}
	}
	if strings.Contains(text, `"secrets":"inherit"`) {
		out = append(out, "every secret")
	}
	return out
}

func newMatches(was, now string, find func(string) []string) []string {
	had := find(was)
	out := slices.DeleteFunc(find(now), func(s string) bool { return slices.Contains(had, s) })
	slices.Sort(out)
	return slices.Compact(out)
}

// values are the strings under key anywhere in a YAML tree, sorted.
func values(v any, key string) []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, e := range t {
				if s, ok := e.(string); ok && k == key {
					out = append(out, s)
					continue
				}
				walk(e)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	slices.Sort(out)
	return out
}

// canon is a value as JSON, its map keys in order, so two can be compared.
func canon(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// A key that is not a string: Go's own printing sorts maps too.
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
