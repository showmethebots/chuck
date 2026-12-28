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
	"time"

	"go.yaml.in/yaml/v3"
)

// flow is a workflow file as the rules read it.
type flow struct {
	on    map[string]any
	perms any // nil when the key is absent
	has   bool
	jobs  map[string]map[string]any
	tree  map[string]any
	// secrets are all it reads.
	secrets []string
}

// parseYAML reads one YAML document as a map; duplicate keys, a second
// document or anything but a map is an error. So is a key that is not a
// string, anywhere: GitHub reads it as one, and the rules would miss the
// whole map it is in. So is a file with more in it than any real one, its
// aliases written out, which is checked before it is: the rules compare
// parts with parts, and a small file made for it could use up chuck's memory.
func parseYAML(b []byte) (map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc, more yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one document")
	}
	values, size := 0, 0
	if !bounded(&doc, 0, &values, &size) {
		return nil, errors.New("too much in it")
	}
	var m map[string]any
	if err := doc.Decode(&m); err != nil {
		return nil, err
	}
	if !stringKeys(m) {
		return nil, errors.New("a key that is not a string")
	}
	return m, nil
}

// Bounds on a workflow or an action: how many values it holds, how much
// text, and how deep they nest.
const (
	maxValues = 20_000 // keys count too
	maxText   = 256 << 10
	maxDepth  = 20
)

// bounded says whether a YAML tree stays within those bounds; values and
// size count what it has seen. It stops as soon as one is passed, so an
// alias inside itself ends too.
func bounded(n *yaml.Node, depth int, values, size *int) bool {
	if n.Kind == yaml.AliasNode {
		return bounded(n.Alias, depth, values, size)
	}
	*values++
	*size += len(n.Value)
	return *values <= maxValues && *size <= maxText && depth <= maxDepth+1 &&
		!slices.ContainsFunc(n.Content, func(c *yaml.Node) bool { return !bounded(c, depth+1, values, size) })
}

func stringKeys(v any) bool {
	switch t := v.(type) {
	case nil, string, bool, int, int64, uint64, float64, time.Time:
		return true
	case map[string]any:
		for _, e := range t {
			if !stringKeys(e) {
				return false
			}
		}
		return true
	case []any:
		return !slices.ContainsFunc(t, func(e any) bool { return !stringKeys(e) })
	}
	return false
}

func parseFlow(b []byte) (*flow, error) {
	m, err := parseYAML(b)
	if err != nil {
		return nil, err
	}
	f := &flow{tree: m, secrets: secretNames(m), on: map[string]any{}, jobs: map[string]map[string]any{}}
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
var outsideTriggers = map[string]bool{"pull_request_target": true, "workflow_run": true, "repository_dispatch": true,
	"issues": true, "issue_comment": true, "discussion": true, "discussion_comment": true, "fork": true, "watch": true, "gollum": true}

var (
	swallow  = regexp.MustCompile(`\|\|\s*(true|:|exit\s+0|echo)|\bset\s+\+e|--passWithNoTests|--pass-with-no-tests|--no-verify|\bexit\s+0\b`)
	pinnedRe = regexp.MustCompile(`@[0-9a-f]{40}$`)
	digestRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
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
	if isNew {
		k.add(Ask, "a new workflow: does a job take the name of a check a merge waits for, or do more than the rules allow?", "", f.Path)
	} else {
		for _, key := range changedKeys(base.tree, head.tree, "on", "permissions", "jobs") {
			k.add(Ask, "a workflow-wide setting changes: do its jobs still check what they did?", key, f.Path)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(base.jobs)) {
		if head.jobs[id] == nil {
			k.add(Ask, "a job is gone or renamed: does another still run its checks?", id, f.Path)
			continue
		}
		k.job(f.Path, id, base.jobs[id], head.jobs[id])
	}
	// The secrets another job of the file read already, and of those the
	// ones every job now reads.
	others := setOf(base.secrets)
	for _, s := range sharedSecrets(base) {
		delete(others, s)
	}
	gained := slices.DeleteFunc(sharedSecrets(head), func(s string) bool { return !others[s] })
	for _, id := range slices.Sorted(maps.Keys(head.jobs)) {
		if base.jobs[id] == nil && !isNew {
			k.add(Ask, "a new job: does it take the name of a check a merge waits for, or do more than the rules allow?", id, f.Path)
			if lenient(head.jobs[id]) {
				k.add(Ask, "a new job may fail without failing the run", id, f.Path)
			}
		}
		k.reach(f.Path, id, base, head, others, gained)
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
	if f.BaseMissing {
		k.add(Ask, "a new local action: does it do more than the rules allow?", "", f.Path)
	} else {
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
		{"name", "a job's name changes: is it still the check a merge waits for?"},
	} {
		if canon(was[c.key]) != canon(now[c.key]) {
			k.add(Ask, c.rule, id, path)
		}
	}
	// Whatever else differs, by name: an env, a default shell, a container.
	for _, key := range changedKeys(was, now, "continue-on-error", "environment", "if", "needs", "runs-on", "strategy", "uses", "name", "steps", "permissions") {
		k.add(Ask, "a job's setting changes: does every step still check what it did?", id+": "+key, path)
	}
	after := map[string]map[string]any{}
	for _, s := range steps(now) {
		after[stepKey(s)] = s
	}
	for _, s := range steps(was) {
		if n := after[stepKey(s)]; n != nil && truthy(n["continue-on-error"]) && !truthy(s["continue-on-error"]) {
			k.add(Refuse, "a step may now fail without failing the job", id, path)
		}
	}
	// A step added in between can change what the ones after it do, and
	// their order can matter, so any difference is a question.
	if canon(was["steps"]) != canon(now["steps"]) {
		k.add(Ask, "steps of a job change: does every check they made still run, in time, and still fail the job?", id, path)
	}
}

// changedKeys are the keys whose values differ between two maps, but for
// those that have a rule of their own.
func changedKeys(was, now map[string]any, except ...string) []string {
	var out []string
	for i, m := range []map[string]any{was, now} {
		for key := range m {
			if !slices.Contains(except, key) && (i == 0 || !hasKey(was, key)) &&
				(hasKey(was, key) != hasKey(now, key) || canon(was[key]) != canon(now[key])) {
				out = append(out, key)
			}
		}
	}
	slices.Sort(out)
	return out
}

// reach asks what one job can newly get at: an environment, whose secrets
// come with it, or a secret only another job of the file read. A secret the
// whole file did not read is a person's call, in commands.
// others are the secrets some job but not every one read before, and gained
// those of them every job reads now.
func (k *check) reach(path, id string, base, head *flow, others map[string]bool, gained []string) {
	was, now := base.jobs[id], head.jobs[id]
	if hasKey(now, "environment") && !hasKey(was, "environment") {
		k.add(Ask, "a job gains an environment, and its secrets", id, path)
	}
	before := setOf(secretNames(was))
	for _, s := range slices.Concat(gained, secretNames(now)) {
		if others[s] && !before[s] {
			k.add(Ask, "a job reads a secret that only another job read", id+": "+s, path)
		}
	}
}

func setOf(ss []string) map[string]bool {
	out := make(map[string]bool, len(ss))
	for _, s := range ss {
		out[s] = true
	}
	return out
}

// sharedSecrets are the secrets a workflow reads outside its jobs, so in all
// of them.
func sharedSecrets(f *flow) []string {
	out := maps.Clone(f.tree)
	delete(out, "jobs")
	return secretNames(out)
}

// images are the containers a workflow's jobs, or a composite action, run.
func images(tree map[string]any) []string {
	var out []string
	one := func(v any) {
		if m, ok := v.(map[string]any); ok {
			v = m["image"]
		}
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	jobs, _ := tree["jobs"].(map[string]any)
	for _, j := range jobs {
		m, _ := j.(map[string]any)
		one(m["container"])
		services, _ := m["services"].(map[string]any)
		for _, s := range services {
			one(s)
		}
	}
	if runs, ok := tree["runs"].(map[string]any); ok {
		if s, _ := runs["image"].(string); strings.HasPrefix(s, "docker://") {
			one(s)
		}
	}
	slices.Sort(out)
	return out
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
	baseImages := images(base)
	for _, i := range images(head) {
		switch {
		case slices.Contains(baseImages, i):
		case strings.Contains(i, "${{"):
			k.add(Ask, "a container image is computed: can it be anything but a pinned one?", i, path)
		case !digestRe.MatchString(i):
			k.add(Refuse, "a container image not pinned to a digest", i, path)
		default:
			k.add(Ask, "a container image is new, or pinned to a different digest", i, path)
		}
	}
	baseSecrets := secretNames(base)
	for _, s := range secretNames(head) {
		if !slices.Contains(baseSecrets, s) {
			k.add(Person, "a workflow reads a secret it did not", s, path)
		}
	}
	baseTaint, headTaint := taint(base), taint(head)
	for _, p := range added(outsiderText(shell(base), baseTaint), outsiderText(shell(head), headTaint)) {
		k.add(Refuse, "text an outsider writes goes into a shell command", p, path)
	}
	for _, p := range added(handedOver(shell(base)), handedOver(shell(head))) {
		k.add(Ask, "a value from elsewhere goes into a shell command: can an outsider write it?", p, path)
	}
	// Anywhere else it is only passed on: into an env, an action's input,
	// an agent's prompt.
	if len(added(outsiderText(passed(base), baseTaint), outsiderText(passed(head), headTaint))) > 0 {
		k.add(Ask, "text an outsider writes is passed on: can it end up in a command, a script or an agent's prompt?", "", path)
	}
	was, now := strings.Join(values(base, "run"), "\n"), strings.Join(values(head, "run"), "\n")
	if len(swallow.FindAllString(now, -1)) > len(swallow.FindAllString(was, -1)) {
		k.add(Ask, "a command's failure may be ignored", "", path)
	}
}

// shellKeys hold what a shell or a script step runs.
var shellKeys = []string{"run", "script", "shell"}

func shell(tree map[string]any) (out []string) {
	for _, key := range shellKeys {
		out = append(out, values(tree, key)...)
	}
	return
}

// passed are the strings of a YAML tree that no shell runs, keys included,
// but for the conditions of jobs and steps and the names of concurrency
// groups, which GitHub only compares.
func passed(tree map[string]any) (out []string) {
	var walk func(at []string, v any)
	walk = func(at []string, v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case []any:
			for _, e := range t {
				walk(at, e)
			}
		case map[string]any:
			inJob := len(at) >= 2 && at[0] == "jobs"
			step := inJob && len(at) == 3 && at[2] == "steps" || slices.Equal(at, []string{"runs", "steps"})
			group := slices.Equal(at, []string{"concurrency"}) || inJob && len(at) == 3 && at[2] == "concurrency"
			for key, e := range t {
				out = append(out, key)
				_, isText := e.(string)
				switch {
				case isText && slices.ContainsFunc(shellKeys, func(s string) bool { return strings.EqualFold(s, key) }):
				case isText && key == "if" && (step || inJob && len(at) == 2), isText && key == "group" && group:
				default:
					walk(append(at[:len(at):len(at)], key), e)
				}
			}
		}
	}
	walk(nil, tree)
	return
}

// added are what now has beyond was, counting repeats.
func added(was, now []string) []string {
	var out []string
	left := slices.Clone(was)
	for _, p := range now {
		if i := slices.Index(left, p); i >= 0 {
			left = slices.Delete(left, i, i+1)
		} else {
			out = append(out, p)
		}
	}
	return out
}

// values are the strings under key, in any case, anywhere in a YAML tree,
// sorted. Runners do not tell the case of an action's input names.
func values(v any, key string) []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, e := range t {
				if s, ok := e.(string); ok && strings.EqualFold(k, key) {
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
