package doctor

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type workflow struct {
	Name        string         `yaml:"name"`
	On          yaml.Node      `yaml:"on"`
	Permissions yaml.Node      `yaml:"permissions"`
	Jobs        map[string]job `yaml:"jobs"`
}

type job struct {
	Name            string    `yaml:"name"`
	If              yaml.Node `yaml:"if"`
	Needs           yaml.Node `yaml:"needs"`
	ContinueOnError yaml.Node `yaml:"continue-on-error"`
	Permissions     yaml.Node `yaml:"permissions"`
	Uses            string    `yaml:"uses"`
	Strategy        yaml.Node `yaml:"strategy"`
	Steps           []step    `yaml:"steps"`
}

type step struct {
	Uses string         `yaml:"uses"`
	Run  string         `yaml:"run"`
	With map[string]any `yaml:"with"`
}

// triggers is the events a workflow runs on, each with its config node.
func (w *workflow) triggers() map[string]*yaml.Node {
	out := map[string]*yaml.Node{}
	on := aliased(&w.On)
	switch on.Kind {
	case yaml.ScalarNode:
		out[on.Value] = nil
	case yaml.SequenceNode:
		for _, n := range on.Content {
			out[aliased(n).Value] = nil
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(on.Content); i += 2 {
			out[on.Content[i].Value] = aliased(on.Content[i+1])
		}
	}
	return out
}

// aliased is what n stands for when it is a YAML alias, and n otherwise.
func aliased(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

// texts is a filter's patterns: GitHub takes one alone as well as a list.
type texts []string

func (t *texts) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode && n.Tag != "!!null" {
		*t = texts{n.Value}
		return nil
	}
	return n.Decode((*[]string)(t))
}

// workflows reads and parses every workflow on the default branch. A file
// that does not parse is an error: nothing can be said of it.
func (r *run) workflows() (map[string]*workflow, error) {
	b, err := r.rd.Get(r.ctx, r.path("/contents/.github/workflows?ref=%s", url.QueryEscape(r.repo.DefaultBranch)))
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dir []struct {
		Path string `json:"path"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b, &dir); err != nil {
		return nil, err
	}
	out := map[string]*workflow{}
	for _, e := range dir {
		if e.Type != "file" || (!strings.HasSuffix(e.Path, ".yml") && !strings.HasSuffix(e.Path, ".yaml")) {
			continue
		}
		f := r.file(e.Path)
		if f.err != nil || !f.found {
			return nil, fmt.Errorf("read %s", e.Path)
		}
		var w workflow
		if err := yaml.Unmarshal(f.data, &w); err != nil {
			return nil, fmt.Errorf("parse %s", e.Path)
		}
		out[e.Path] = &w
	}
	return out, nil
}

func jobName(id string, j job) string {
	if j.Name != "" {
		return j.Name
	}
	return id
}

// oneCheck says the job reports one check, by the name the file gives it: not
// a reusable or matrix job, nor one named by an expression.
func (j job) oneCheck() bool {
	return j.Uses == "" && j.Strategy.Kind == 0 && !strings.Contains(j.Name, "${{")
}

// PullRequestChecks is the checks a workflow reports on a pull request, as
// far as the file alone says. One that does not parse reports none.
func PullRequestChecks(data []byte) []string {
	var w workflow
	if yaml.Unmarshal(data, &w) != nil {
		return nil
	}
	if _, ok := w.triggers()["pull_request"]; !ok {
		return nil
	}
	var names []string
	for id, j := range w.Jobs {
		if j.oneCheck() {
			names = append(names, jobName(id, j))
		}
	}
	slices.Sort(names)
	return names
}

// GateJobs is one entry for each job of a workflow that reports the check
// called name on the head of a pull request into branch: why a gate cannot
// wait for it, or "" when it can. GitHub waits forever for a check whose
// workflow a filter skipped, and takes a job that was skipped as passed.
func GateJobs(data []byte, branch, name string) []string {
	var w workflow
	if yaml.Unmarshal(data, &w) != nil {
		return nil
	}
	r := &run{}
	r.repo.DefaultBranch = branch
	var why string
	t := w.triggers()
	if n, ok := t["pull_request"]; ok {
		switch runs, always := r.pullRuns(n); {
		case !runs:
			why = "does not run on pull requests into " + branch
		case !always:
			why = "does not run on every pull request (on.pull_request has a filter), and the gate would wait for it forever"
		}
	} else {
		// The other events GitHub counts a check of for a pull request.
		reports := slices.ContainsFunc([]string{"pull_request_target", "pull_request_review", "deployment", "deployment_status"},
			func(e string) bool { _, ok := t[e]; return ok })
		if n, ok := t["push"]; ok && !reports {
			reports, _ = r.pushOnLanes(n)
		}
		if !reports {
			return nil
		}
		why = "does not run on pull_request"
	}
	var out []string
	for id, j := range w.Jobs {
		if !j.oneCheck() || jobName(id, j) != name {
			continue
		}
		always := j.If.Kind == yaml.ScalarNode && strings.Trim(j.If.Value, "${} ") == "always()"
		switch {
		case why != "":
			out = append(out, why)
		case j.If.Kind != 0 && !always:
			out = append(out, "has an if, and GitHub takes a job that was skipped as passed")
		case j.Needs.Kind != 0 && !always:
			out = append(out, "is skipped when a job it needs fails, which GitHub takes as passed (it wants if: always(), and to fail then)")
		case j.ContinueOnError.Kind != 0 && j.ContinueOnError.Value != "false":
			out = append(out, "has continue-on-error, so it can pass when it fails")
		default:
			out = append(out, "")
		}
	}
	slices.Sort(out)
	return out
}

// actionsGlob compiles a workflow branch filter: ** crosses "/", * does not.
func actionsGlob(p string) *regexp.Regexp {
	q := regexp.QuoteMeta(p)
	q = strings.ReplaceAll(q, `\*\*`, ".*")
	q = strings.ReplaceAll(q, `\*`, "[^/]*")
	q = strings.ReplaceAll(q, `\?`, "?")
	re, err := regexp.Compile("^" + q + "$")
	if err != nil {
		return regexp.MustCompile(".*") // unreadable: assume it matches
	}
	return re
}

// canReach says a branch filter could match some branch in lane.
func canReach(pattern, lane string) bool {
	i := strings.IndexAny(pattern, "*?+[")
	if i < 0 {
		return strings.HasPrefix(pattern, lane)
	}
	return strings.HasPrefix(pattern[:i], lane) || strings.HasPrefix(lane, pattern[:i])
}

// pushOnLanes says whether a push trigger runs on builder branches, whose
// runs report on their pull request's head, and whether it may skip some.
func (r *run) pushOnLanes(n *yaml.Node) (runs, partial bool) {
	if n == nil || n.Kind != yaml.MappingNode {
		return true, false
	}
	var cfg struct {
		Branches       texts `yaml:"branches"`
		BranchesIgnore texts `yaml:"branches-ignore"`
		Tags           texts `yaml:"tags"`
		TagsIgnore     texts `yaml:"tags-ignore"`
		Paths          texts `yaml:"paths"`
		PathsIgnore    texts `yaml:"paths-ignore"`
	}
	if n.Decode(&cfg) != nil {
		return true, true
	}
	partial = len(cfg.Paths) > 0 || len(cfg.PathsIgnore) > 0
	switch {
	case len(cfg.BranchesIgnore) > 0:
		return true, true
	case len(cfg.Branches) == 0:
		// A tags-only filter runs on no branch.
		return len(cfg.Tags) == 0 && len(cfg.TagsIgnore) == 0, partial
	}
	if !slices.ContainsFunc(cfg.Branches, func(p string) bool { return p != r.repo.DefaultBranch }) {
		return false, false
	}
	if len(r.lanes) == 0 {
		return true, true
	}
	reach, all := false, true
	for _, lane := range r.lanes {
		matched := false
		for _, p := range cfg.Branches {
			p, negated := strings.CutPrefix(p, "!")
			if negated {
				all = false
				continue
			}
			reach = reach || canReach(p, lane)
			matched = matched || actionsGlob(p).MatchString(lane+"doctor-probe")
		}
		all = all && matched
	}
	return reach, partial || !all
}

// pullRequestJobs are the jobs of workflows that pull requests or pushes to
// a builder's branch trigger, each saying which heads it reports on.
// unknown names what could not be decided: a matrix or reusable job, or
// a name built from an expression.
func (r *run) pullRequestJobs() (jobs []pullJob, unknown []string, err error) {
	wfs, err := r.workflows()
	if err != nil {
		return nil, nil, err
	}
	for path, w := range wfs {
		t := w.triggers()
		runs, always, triggered := false, false, false
		for _, name := range []string{"pull_request", "pull_request_target"} {
			if n, ok := t[name]; ok {
				some, every := r.pullRuns(n)
				runs, always, triggered = runs || some, always || every, true
			}
		}
		if n, ok := t["push"]; ok {
			if push, partial := r.pushOnLanes(n); push {
				runs, always, triggered = true, always || !partial, true
			}
		}
		if !triggered {
			continue
		}
		for id, j := range w.Jobs {
			name := jobName(id, j)
			if !j.oneCheck() {
				unknown = append(unknown, path+": job "+id+" has a name a static read cannot decide (reusable, matrix or expression)")
				continue
			}
			jobs = append(jobs, pullJob{file: path, name: name, conditional: j.If.Kind != 0, never: !runs, skippable: !always})
		}
	}
	slices.Sort(unknown)
	slices.SortFunc(jobs, func(a, b pullJob) int { return strings.Compare(a.file+"\x00"+a.name, b.file+"\x00"+b.name) })
	return jobs, unknown, nil
}

func (r *run) checkSecrets() {
	const c = "secrets"
	b, err := r.rd.Get(r.ctx, r.path("/actions/secrets"))
	var s struct {
		Total int `json:"total_count"`
	}
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil {
		r.unread(c, "the repository secrets", err, FixAdmin)
		return
	}
	if s.Total > 0 {
		r.miss(c, fmt.Sprintf("%d repository secrets; move each into an environment limited to %s", s.Total, r.repo.DefaultBranch), FixAdmin)
		return
	}
	// An organization secret shared with the repo reaches jobs on any ref,
	// as a repository secret does. A user's repo has none.
	if r.repo.Owner.Type != "User" {
		b, err = r.rd.Get(r.ctx, r.path("/actions/organization-secrets"))
		var org struct {
			Total int `json:"total_count"`
		}
		if err == nil {
			err = json.Unmarshal(b, &org)
		}
		if err != nil {
			r.unread(c, "the organization secrets", err, FixAdmin)
			return
		}
		if org.Total > 0 {
			r.miss(c, fmt.Sprintf("%d organization secrets are shared with this repo; move each into an environment limited to %s", org.Total, r.repo.DefaultBranch), FixAdmin)
			return
		}
	}
	b, err = r.rd.Get(r.ctx, r.path("/environments?per_page=100"))
	var envs struct {
		Environments []struct {
			Name string `json:"name"`
		} `json:"environments"`
	}
	if err == nil {
		err = json.Unmarshal(b, &envs)
	}
	if err != nil {
		r.unread(c, "the environments", err, FixAdmin)
		return
	}
	var bad, hidden []string
	var hiddenErr error
	for _, e := range envs.Environments {
		en := url.PathEscape(e.Name)
		b, err := r.rd.Get(r.ctx, r.path("/environments/%s/secrets", en))
		var es struct {
			Total int `json:"total_count"`
		}
		if err == nil {
			err = json.Unmarshal(b, &es)
		}
		if err != nil {
			r.unread(c, "environment "+e.Name+"'s secrets", err, FixAdmin)
			return
		}
		if es.Total == 0 {
			continue
		}
		b, err = r.rd.Get(r.ctx, r.path("/environments/%s/deployment-branch-policies", en))
		var pol struct {
			Policies []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"branch_policies"`
		}
		if err == nil {
			err = json.Unmarshal(b, &pol)
		}
		if r.refused(err) {
			hidden, hiddenErr = append(hidden, e.Name), err
			continue
		}
		if err != nil || len(pol.Policies) != 1 || pol.Policies[0].Name != r.repo.DefaultBranch ||
			(pol.Policies[0].Type != "" && pol.Policies[0].Type != "branch") {
			bad = append(bad, e.Name)
		}
	}
	if len(bad) > 0 {
		r.miss(c, "environments with secrets not limited to "+r.repo.DefaultBranch+" alone: "+strings.Join(bad, ", "), FixAdmin)
		return
	}
	if len(hidden) > 0 {
		r.unread(c, "the branch policy of these environments: "+strings.Join(hidden, ", "), hiddenErr, FixAdmin)
		return
	}
	r.pass(c, "no repository or organization secrets; every environment with secrets is limited to "+r.repo.DefaultBranch)
}

// privilegedTriggers run in the base repo's context on events anyone can
// cause.
var privilegedTriggers = []string{"pull_request_target", "workflow_run", "issue_comment", "repository_dispatch", "issues", "discussion", "discussion_comment", "pull_request_review", "pull_request_review_comment", "commit_comment", "gollum", "fork"}

var (
	exprRe = regexp.MustCompile(`\$\{\{(.*?)\}\}`)
	// eventText is an expression that carries text someone else wrote.
	eventText = regexp.MustCompile(`(?i)github\.(?:event|head_ref)\b|toJSON\(\s*github|\binputs\b|github\[`)
	// indirect is an expression whose value was built elsewhere in the
	// workflow, maybe from event text.
	indirect   = regexp.MustCompile(`(?i)\b(?:env|steps|needs)\s*[.\[]`)
	ghCheckout = regexp.MustCompile(`\bgh\s+pr\s+checkout\b`)
	gitMoves   = regexp.MustCompile(`\bgit\b[^\n;&|]*\s(?:fetch|pull|checkout|switch|clone)\b`)
	// safeEvent is the few event fields that are numbers.
	safeEvent  = regexp.MustCompile(`^\s*github\.event\.(?:pull_request\.number|issue\.number|number|workflow_run\.id)\s*$`)
	safeRef    = regexp.MustCompile(`^\s*\$\{\{\s*(?:github\.sha|github\.base_ref|github\.event\.pull_request\.base\.(?:sha|ref)|github\.event\.repository\.default_branch)\s*\}\}\s*$`)
	branchCode = regexp.MustCompile(`head|merge|refs/pull|workflow_run|client_payload|inputs\.|issue|comment|forkee`)
)

func writeScopes(n yaml.Node) (scopes []string) {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value == "write-all" {
			return []string{"write-all"}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i+1].Value == "write" {
				scopes = append(scopes, n.Content[i].Value)
			}
		}
	}
	return scopes
}

// defaultOnly says a workflow runs only on the default branch.
func defaultOnly(w *workflow, def string) bool {
	for name, n := range w.triggers() {
		switch name {
		case "schedule", "workflow_call", "release":
		// GitHub runs these from the default branch. The two pull request
		// review triggers are not here: they run on the PR's merge ref.
		case "issues", "issue_comment", "discussion", "discussion_comment", "workflow_run", "repository_dispatch", "pull_request_target":
		case "push":
			if n == nil || n.Kind != yaml.MappingNode {
				return false
			}
			var cfg struct {
				Branches []string `yaml:"branches"`
				Tags     []string `yaml:"tags"`
			}
			if n.Decode(&cfg) != nil || len(cfg.Tags) > 0 || len(cfg.Branches) != 1 || cfg.Branches[0] != def {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (r *run) checkWorkflows() {
	const scope, trig = "workflows: token scope", "workflows: privileged triggers"
	wfs, err := r.workflows()
	if err != nil {
		r.miss(scope, readErr("the workflows", err), FixAdmin)
		r.miss(trig, readErr("the workflows", err), FixAdmin)
		return
	}
	defWrite := false
	var defErr error // why chuck's server could not read the default
	if b, err := r.rd.Get(r.ctx, r.path("/actions/permissions/workflow")); err == nil {
		var p struct {
			Default string `json:"default_workflow_permissions"`
		}
		defWrite = json.Unmarshal(b, &p) != nil || p.Default != "read"
	} else {
		defWrite = true // unreadable: assume the wide default
		if r.opt.Server {
			defErr = err
		}
	}
	paths := make([]string, 0, len(wfs))
	for p := range wfs {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	var wide, wideReview, wideUnread, danger, dangerReview []string
	for _, p := range paths {
		w := wfs[p]
		ids := make([]string, 0, len(w.Jobs))
		for id := range w.Jobs {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			j := w.Jobs[id]
			perms := w.Permissions
			if j.Permissions.Kind != 0 {
				perms = j.Permissions
			}
			var ws []string
			if perms.Kind == 0 {
				switch {
				case defErr != nil:
					ws = []string{"it sets no permissions, and chuck " + readErr("the repo's default token scope", defErr)}
				case defWrite:
					ws = []string{"the repo's default token scope is write"}
				}
			} else {
				ws = writeScopes(perms)
			}
			if len(ws) == 0 || defaultOnly(w, r.repo.DefaultBranch) {
				continue
			}
			msg := fmt.Sprintf("%s job %s: %s", p, id, strings.Join(ws, ", "))
			switch {
			case perms.Kind == 0 && r.refused(defErr):
				wideUnread = append(wideUnread, p+" job "+id)
			case perms.Kind == 0 && defErr != nil:
				// A failed read is a miss whatever the job's if says.
				wide = append(wide, msg)
			case j.If.Kind != 0 && strings.Contains(j.If.Value, "github.ref"):
				wideReview = append(wideReview, msg+" (its if mentions the ref; a static read cannot decide)")
			default:
				wide = append(wide, msg)
			}
		}
		for _, t := range privilegedTriggers {
			if _, ok := w.triggers()[t]; !ok {
				continue
			}
			bad, rev := privilegedProblems(w)
			for _, m := range bad {
				danger = append(danger, p+": "+m)
			}
			for _, m := range rev {
				dangerReview = append(dangerReview, p+": "+m)
			}
			break
		}
	}
	if len(wideUnread) > 0 {
		unread := "chuck's App has no permission to read the repo's default token scope, which these jobs use: " + strings.Join(wideUnread, ", ")
		if len(wide)+len(wideReview) == 0 {
			r.add(scope, NotChecked, unread, FixWriter)
		} else {
			// The row says the worse thing, and this beside it.
			r.settle(scope, "", appendIf(wide, unread), appendIf(wideReview, unread))
		}
	} else {
		r.settle(scope, "no job that can run on another ref holds write or id-token", wide, wideReview)
	}
	r.settle(trig, "no privileged-trigger workflow checks out branch code or puts event text in a shell", danger, dangerReview)
}

// appendIf adds s to a list that already says something.
func appendIf(list []string, s string) []string {
	if len(list) == 0 {
		return nil
	}
	return append(list, s)
}

// settle turns lists of misses and reviews into one row.
func (r *run) settle(check, ok string, miss, review []string) {
	switch {
	case len(miss) > 0:
		r.miss(check, strings.Join(miss, "; "), FixWriter)
	case len(review) > 0:
		r.add(check, Review, strings.Join(review, "; "), FixWriter)
	default:
		r.pass(check, ok)
	}
}

// privilegedProblems reads a privileged-trigger workflow's steps.
func privilegedProblems(w *workflow) (bad, review []string) {
	ids := make([]string, 0, len(w.Jobs))
	for id := range w.Jobs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		j := w.Jobs[id]
		if j.Uses != "" {
			review = append(review, "job "+id+" calls a reusable workflow")
		}
		for i, s := range j.Steps {
			at := fmt.Sprintf("job %s step %d", id, i+1)
			if strings.HasPrefix(s.Uses, "./") {
				review = append(review, at+" runs a local action from the checkout")
			}
			if strings.HasPrefix(s.Uses, "actions/checkout") {
				for _, key := range []string{"ref", "repository"} {
					v, _ := s.With[key].(string)
					if !strings.Contains(v, "${{") || safeRef.MatchString(v) {
						continue
					}
					if branchCode.MatchString(v) {
						bad = append(bad, at+" checks out branch code ("+key+": "+oneLine(v)+")")
					} else {
						review = append(review, at+" checks out a "+key+" a static read cannot decide")
					}
				}
			}
			for _, m := range exprRe.FindAllStringSubmatch(s.Run, -1) {
				switch {
				case eventText.MatchString(m[1]) && !safeEvent.MatchString(m[1]):
					bad = append(bad, at+" puts "+oneLine(m[1])+" in a shell")
				case indirect.MatchString(m[1]):
					review = append(review, at+" puts "+oneLine(m[1])+" in a shell; a static read cannot decide what it holds")
				}
			}
			switch {
			case ghCheckout.MatchString(s.Run):
				bad = append(bad, at+" checks out branch code (gh pr checkout)")
			case gitMoves.MatchString(s.Run):
				review = append(review, at+" runs git to get code; a static read cannot decide whose")
			}
			// A github-script step runs its script as JavaScript: event text
			// there is the same injection. Event text in any other input
			// depends on what the action does with it.
			for _, key := range slices.Sorted(maps.Keys(s.With)) {
				v := s.With[key]
				val, _ := v.(string)
				isScript := strings.HasPrefix(s.Uses, "actions/github-script") && key == "script"
				for _, m := range exprRe.FindAllStringSubmatch(val, -1) {
					if isScript && !eventText.MatchString(m[1]) && indirect.MatchString(m[1]) {
						review = append(review, at+" puts "+oneLine(m[1])+" in a script; a static read cannot decide what it holds")
					}
					if !eventText.MatchString(m[1]) || safeEvent.MatchString(m[1]) {
						continue
					}
					if isScript {
						bad = append(bad, at+" puts "+oneLine(m[1])+" in a script")
					} else if key != "ref" && key != "repository" {
						review = append(review, at+" passes "+oneLine(m[1])+" to "+s.Uses+" (with: "+key+"); a static read cannot decide")
					}
				}
			}
		}
	}
	return bad, review
}

// pullRuns says whether a pull request trigger runs on pull requests into
// the default branch at all, and whether it runs on every head of each.
func (r *run) pullRuns(n *yaml.Node) (runs, always bool) {
	if n == nil || n.Kind != yaml.MappingNode {
		return true, true
	}
	var cfg struct {
		Branches       texts `yaml:"branches"`
		BranchesIgnore texts `yaml:"branches-ignore"`
		Paths          texts `yaml:"paths"`
		PathsIgnore    texts `yaml:"paths-ignore"`
		Types          texts `yaml:"types"`
	}
	if n.Decode(&cfg) != nil {
		return true, false
	}
	// The branch filters name base branches.
	def := r.repo.DefaultBranch
	runs = len(cfg.Branches) == 0
	for _, p := range cfg.Branches {
		p, negated := strings.CutPrefix(p, "!")
		if actionsGlob(p).MatchString(def) {
			runs = !negated
		}
	}
	if slices.ContainsFunc(cfg.BranchesIgnore, func(p string) bool { return actionsGlob(p).MatchString(def) }) {
		runs = false
	}
	// A pattern actionsGlob does not read could match or not.
	if slices.ContainsFunc(slices.Concat(cfg.Branches, cfg.BranchesIgnore), func(p string) bool { return strings.ContainsAny(p, `[]+\`) }) {
		return runs, false
	}
	// A new head is an opened or a synchronize event.
	newHeads := len(cfg.Types) == 0 || (slices.Contains(cfg.Types, "opened") && slices.Contains(cfg.Types, "synchronize"))
	return runs, runs && newHeads && len(cfg.Paths) == 0 && len(cfg.PathsIgnore) == 0
}
