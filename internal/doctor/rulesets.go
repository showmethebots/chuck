package doctor

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
)

type ruleset struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Target      string `json:"target"`
	Enforcement string `json:"enforcement"`
	Conditions  struct {
		RefName *struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"ref_name"`
	} `json:"conditions"`
	Rules []struct {
		Type       string          `json:"type"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"rules"`
	// BypassActors is nil when GitHub leaves the list out, which it does
	// for a caller without write access to the ruleset. That is not the
	// same as an empty list.
	BypassActors *[]struct {
		ActorID    int64  `json:"actor_id"`
		ActorType  string `json:"actor_type"`
		BypassMode string `json:"bypass_mode"`
	} `json:"bypass_actors"`
}

type prParams struct {
	Count          int  `json:"required_approving_review_count"`
	DismissStale   bool `json:"dismiss_stale_reviews_on_push"`
	CodeOwner      bool `json:"require_code_owner_review"`
	LastPushApprov bool `json:"require_last_push_approval"`
}

type requiredCheck struct {
	Context       string `json:"context"`
	IntegrationID int64  `json:"integration_id"`
}

// readRulesets reads every ruleset that applies to the repo, the org's
// included, with its rules.
func (r *run) readRulesets() {
	b, err := r.rd.Get(r.ctx, r.path("/rulesets?includes_parents=true&per_page=100"))
	var list []struct {
		ID int64 `json:"id"`
	}
	if err == nil {
		err = json.Unmarshal(b, &list)
	}
	if err != nil {
		r.miss("rulesets", readErr("the rulesets", err), FixAdmin)
		return
	}
	for _, l := range list {
		b, err := r.rd.Get(r.ctx, r.path("/rulesets/%d?includes_parents=true", l.ID))
		var rs ruleset
		if err == nil {
			err = json.Unmarshal(b, &rs)
		}
		if err != nil {
			r.miss("rulesets", readErr(fmt.Sprintf("ruleset %d", l.ID), err), FixAdmin)
			return
		}
		r.sets = append(r.sets, rs)
	}
	r.setsOK = true
}

// refGlob compiles a ruleset ref pattern as GitHub matches it (fnmatch with
// FNM_PATHNAME): "**/" is zero or more directories, and every other * or ?
// stays inside one segment, a trailing ** included.
func refGlob(p string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "**/") && (i == 0 || p[i-1] == '/'):
			b.WriteString("(?:[^/]*/)*")
			i += 2
		case p[i] == '*':
			b.WriteString("[^/]*")
		case p[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

func (r *run) refMatches(patterns []string, ref string) bool {
	for _, p := range patterns {
		switch p {
		case "~ALL":
			return true
		case "~DEFAULT_BRANCH":
			if ref == "refs/heads/"+r.repo.DefaultBranch {
				return true
			}
		default:
			if refGlob(p).MatchString(ref) {
				return true
			}
		}
	}
	return false
}

// applies says whether an active ruleset of this target covers ref.
func (r *run) applies(rs ruleset, target, ref string) bool {
	if rs.Enforcement != "active" || rs.Target != target || rs.Conditions.RefName == nil {
		return false
	}
	c := rs.Conditions.RefName
	return r.refMatches(c.Include, ref) && !r.refMatches(c.Exclude, ref)
}

// rulesFor is the parameters of every rule of type typ that applies to
// ref; ok is false when none does.
func (r *run) rulesFor(typ, target, ref string) (params []json.RawMessage, ok bool) {
	for _, rs := range r.sets {
		if !r.applies(rs, target, ref) {
			continue
		}
		for _, rule := range rs.Rules {
			if rule.Type == typ {
				params, ok = append(params, rule.Parameters), true
			}
		}
	}
	return params, ok
}

func (r *run) defaultRef() string { return "refs/heads/" + r.repo.DefaultBranch }

func (r *run) pullRequest() (p prParams, ok bool) {
	raw, ok := r.rulesFor("pull_request", "branch", r.defaultRef())
	for _, m := range raw {
		var q prParams
		_ = json.Unmarshal(m, &q)
		p.Count = max(p.Count, q.Count)
		p.DismissStale = p.DismissStale || q.DismissStale
		p.CodeOwner = p.CodeOwner || q.CodeOwner
		p.LastPushApprov = p.LastPushApprov || q.LastPushApprov
	}
	return p, ok
}

func (r *run) requiredChecks() []requiredCheck {
	raw, _ := r.rulesFor("required_status_checks", "branch", r.defaultRef())
	var out []requiredCheck
	for _, m := range raw {
		var q struct {
			Checks []requiredCheck `json:"required_status_checks"`
		}
		_ = json.Unmarshal(m, &q)
		out = append(out, q.Checks...)
	}
	return out
}

// gateKind is the gate this repo is held to: the one asked for, or by
// what it requires.
func (r *run) gateKind() Gate {
	if r.opt.Gate != GateAuto {
		return r.opt.Gate
	}
	for _, c := range r.requiredChecks() {
		if c.Context == LoopContext {
			return GateChuck
		}
	}
	return GateOwner
}

func (r *run) checkMergeGate() {
	const pre = "default branch: "
	if !r.setsOK {
		return
	}
	pr, hasPR := r.pullRequest()
	r.gate = r.gateKind()
	if hasPR {
		r.pass(pre+"pull request required", "")
	} else {
		r.miss(pre+"pull request required", "no active ruleset requires a pull request", FixAdmin)
	}
	r.flag(pre+"code-owner review", hasPR && pr.CodeOwner, "the pull_request rule does not require code-owner review")
	r.flag(pre+"stale approvals dismissed", hasPR && pr.DismissStale, "the pull_request rule keeps approvals after a push")
	_, del := r.rulesFor("deletion", "branch", r.defaultRef())
	r.flag(pre+"no deletion", del, "no active ruleset blocks deleting it")
	_, ff := r.rulesFor("non_fast_forward", "branch", r.defaultRef())
	r.flag(pre+"no force push", ff, "no active ruleset blocks a force push")

	r.checkGateBypass(pre + "no bypass actors")

	switch r.gate {
	case GateOwner:
		ok := hasPR && pr.Count >= 1 && pr.LastPushApprov
		r.flag(pre+"gate owner-reviewed", ok, "needs one approval and approval of the last push")
	case GateChuck:
		found := false
		for _, c := range r.requiredChecks() {
			if c.Context == LoopContext && c.IntegrationID != 0 && c.IntegrationID == r.opt.ChuckAppID {
				found = true
			}
		}
		detail := LoopContext + " is not required with chuck's App as its source"
		if r.opt.ChuckAppID == 0 {
			detail = "chuck's App id is not known (pass it); cannot check the source of " + LoopContext
		}
		// No App's approval counts, so a required approval would wait on a
		// person nobody asked.
		if found && (pr.Count > 0 || pr.LastPushApprov) {
			found, detail = false, "a ruleset also requires an approval (approving review count or last push approval); beside "+LoopContext+" only code-owner review may be required"
		}
		r.flag(pre+"gate chuck-gated", found, detail)
	default:
		r.miss(pre+"gate", fmt.Sprintf("unknown gate %q", r.gate), FixOperator)
	}
}

// adminPullRequestsOnly says whether rs lets through only repository
// admins, and only to merge a pull request: the one bypass `chuck repo
// org-setup` gives the chuck gate (#114). No App has that role by being an
// App, so chuck and its builders stay bound.
func adminPullRequestsOnly(rs ruleset) bool {
	if rs.BypassActors == nil || len(*rs.BypassActors) == 0 {
		return false
	}
	for _, a := range *rs.BypassActors {
		if a.ActorType != "RepositoryRole" || a.ActorID != adminRoleID || a.BypassMode != "pull_request" {
			return false
		}
	}
	return true
}

// checkGateBypass looks for anyone let through the default branch's
// rulesets. A chuck-gated ruleset may let only admins through, on a pull
// request, so that chuck's App is bound; under the owner-reviewed gate a
// person decides.
func (r *run) checkGateBypass(c string) {
	var listed, hidden []string
	admins := ""
	for _, rs := range r.sets {
		if !r.applies(rs, "branch", r.defaultRef()) {
			continue
		}
		switch {
		case rs.BypassActors == nil:
			hidden = append(hidden, fmt.Sprintf("%q", rs.Name))
		case r.gate == GateChuck && adminPullRequestsOnly(rs):
			admins = "no App can bypass; repository admins may, to merge a pull request"
		case len(*rs.BypassActors) > 0:
			listed = append(listed, fmt.Sprintf("%q", rs.Name))
		}
	}
	detail := "bypass actors on ruleset " + strings.Join(listed, ", ")
	switch {
	case len(listed) > 0 && r.gate == GateChuck:
		r.miss(c, detail, FixAdmin)
	case len(listed) > 0:
		r.add(c, Review, detail, FixAdmin)
	case len(hidden) > 0:
		r.add(c, Review, "GitHub hides the bypass list from a caller without write access to the ruleset: "+strings.Join(hidden, ", "), FixAdmin)
	default:
		r.pass(c, admins)
	}
}

func (r *run) flag(check string, ok bool, missDetail string) {
	if ok {
		r.pass(check, "")
		return
	}
	r.miss(check, missDetail, FixAdmin)
}

// pullJob is one job that may report on a pull request's head.
type pullJob struct {
	file, name string
	// conditional is a job with an if: skipped, it still reports.
	conditional bool
	// never and skippable come from the workflow's triggers: it runs on no
	// pull request, or not on every head. A check that is required and never
	// reported stays pending.
	never, skippable bool
}

func (r *run) checkRequiredChecks() {
	if !r.setsOK {
		return
	}
	jobs, unknown, err := r.pullRequestJobs()
	if err != nil {
		r.miss("required checks", readErr("the workflows", err), FixAdmin)
		return
	}
	req := r.requiredChecks()
	// One job that reports on every head is enough for its check name.
	steady := map[string]bool{}
	for _, j := range jobs {
		steady[j.name] = steady[j.name] || !j.skippable
	}
	var missing, review []string
	for _, j := range jobs {
		ok := slices.ContainsFunc(req, func(c requiredCheck) bool {
			return c.Context == j.name && c.IntegrationID == githubActionsAppID
		})
		switch {
		case ok && !steady[j.name]:
			review = append(review, j.name+" (required, but its triggers can skip a pull request, which then cannot merge)")
		case ok || j.never:
		case j.conditional || j.skippable:
			review = append(review, j.name+" (runs conditionally)")
		default:
			missing = append(missing, j.name)
		}
	}
	slices.Sort(missing)
	switch {
	case len(missing) > 0:
		r.miss("required checks", "a pull request's head runs "+strings.Join(missing, ", ")+" but no ruleset requires it from GitHub Actions", FixAdmin)
	case len(review)+len(unknown) > 0:
		r.add("required checks", Review, strings.Join(append(review, unknown...), "; "), FixAdmin)
	default:
		r.pass("required checks", fmt.Sprintf("%d CI jobs, each required from GitHub Actions", len(jobs)))
	}
}

// laneProbes are refs that must be open to builders, and refs that must
// not be.
func (r *run) laneProbes() (open, locked []string) {
	for _, l := range r.lanes {
		open = append(open, "refs/heads/"+l+"doctor-probe")
	}
	locked = []string{"refs/heads/doctor-probe", "refs/heads/doctor-probe/x"}
	for _, l := range r.lanes {
		dir := strings.TrimSuffix(l, "/")
		if i := strings.LastIndex(dir, "/"); i >= 0 {
			p := "refs/heads/" + dir[:i] + "/doctor-probe-lane"
			if !slices.ContainsFunc(r.lanes, func(l string) bool { return strings.HasPrefix(p, "refs/heads/"+l) }) {
				locked = append(locked, p)
			}
		}
	}
	return open, locked
}

// lockGap says why the lock on typ may leave refs open that the probes did
// not try, or "" when it does not. target is "branch" or "tag". A lock is
// whole when a ruleset with it includes every ref and leaves out only
// patterns another lock names and, for branches, the default branch and the
// builder lanes.
func (r *run) lockGap(target, typ string) string {
	all, noun := "refs/heads/**/*", "branch"
	if target == "tag" {
		all, noun = "refs/tags/**/*", "tag"
	}
	var locks []ruleset
	named := map[string]bool{}
	for _, rs := range r.sets {
		if rs.Enforcement != "active" || rs.Target != target || rs.Conditions.RefName == nil {
			continue
		}
		for _, rule := range rs.Rules {
			if rule.Type != typ {
				continue
			}
			locks = append(locks, rs)
			if len(rs.Conditions.RefName.Exclude) == 0 {
				for _, p := range rs.Conditions.RefName.Include {
					named[p] = true
				}
			}
			break
		}
	}
	var open []string
	everything := false
	for _, rs := range locks {
		c := rs.Conditions.RefName
		if !slices.Contains(c.Include, "~ALL") && !slices.Contains(c.Include, all) {
			continue
		}
		everything = true
		var out []string
		for _, p := range c.Exclude {
			inLane := slices.ContainsFunc(r.lanes, func(l string) bool { return strings.HasPrefix(p, "refs/heads/"+l) })
			isDefault := p == "~DEFAULT_BRANCH" || p == r.defaultRef()
			if !named[p] && (target == "tag" || (!isDefault && !inLane)) {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return ""
		}
		open = append(open, out...)
	}
	if !everything {
		return "no " + typ + " lock includes every " + noun
	}
	slices.Sort(open)
	return "the " + typ + " lock also leaves out " + strings.Join(slices.Compact(open), ", ")
}

func (r *run) checkLocks() {
	if !r.setsOK {
		return
	}
	// The lanes come from the builders loop.json names; without every one of
	// them the lock check can say nothing.
	why := ""
	switch {
	case r.loop == nil:
		why = "builder lanes are unknown until loop.json passes chuck validate"
	case len(r.builders) < len(r.loop.Builders):
		why = "loop.json names a builder that chuck.yaml does not list, so its lane and App are unknown"
	}
	if why != "" {
		r.add("branch locks", Review, why, FixWriter)
		r.tagLock()
		r.checkBypass(why)
		return
	}
	open, locked := r.laneProbes()
	var bad, unsure []string
	for _, ref := range locked {
		for _, typ := range []string{"creation", "update"} {
			if _, ok := r.rulesFor(typ, "branch", ref); !ok {
				bad = append(bad, typ+" is not locked on "+strings.TrimPrefix(ref, "refs/heads/"))
			}
		}
	}
	for _, ref := range open {
		for _, typ := range []string{"creation", "update"} {
			if _, ok := r.rulesFor(typ, "branch", ref); ok {
				bad = append(bad, typ+" is locked on a builder lane ("+strings.TrimPrefix(ref, "refs/heads/")+")")
			}
		}
	}
	for _, typ := range []string{"creation", "update"} {
		if g := r.lockGap("branch", typ); g != "" {
			unsure = append(unsure, g)
		}
	}
	switch {
	case len(bad) > 0:
		r.miss("branch locks", strings.Join(bad, "; "), FixAdmin)
	case len(unsure) > 0:
		r.add("branch locks", Review, strings.Join(unsure, "; "), FixAdmin)
	default:
		r.pass("branch locks", fmt.Sprintf("every other branch locked; %d builder lanes open", len(open)))
	}

	r.tagLock()
	r.checkBypass("")
}

// checkBypass misses on a builder App a ruleset lets through. unknown says
// why not every builder is known, which leaves the row a review.
func (r *run) checkBypass(unknown string) {
	const c = "builder bypass"
	var byp, hidden []string
	for _, rs := range r.sets {
		if rs.Enforcement != "active" {
			continue
		}
		if rs.BypassActors == nil {
			hidden = append(hidden, fmt.Sprintf("%q", rs.Name))
			continue
		}
		for _, a := range *rs.BypassActors {
			for _, b := range r.builders {
				if a.ActorType == "Integration" && a.ActorID == b.AppID {
					byp = append(byp, fmt.Sprintf("builder %s can bypass ruleset %q", b.Name, rs.Name))
				}
			}
		}
	}
	switch {
	case len(byp) > 0:
		r.miss(c, strings.Join(byp, "; "), FixAdmin)
	case unknown != "":
		r.add(c, Review, unknown, FixWriter)
	case len(hidden) > 0:
		r.add(c, Review, "GitHub hides the bypass list from a caller without write access to the ruleset: "+strings.Join(hidden, ", "), FixAdmin)
	default:
		r.pass(c, "no active ruleset a builder App can bypass")
	}
}

// loopRisk is the risk paths loop.json names, or none.
func (r *run) loopRisk() []string {
	if r.loop == nil {
		return nil
	}
	return r.loop.RiskPaths
}

func (r *run) checkLoop() {
	const c = "loop.json"
	f := r.file(config.LoopFile)
	switch {
	case f.err != nil:
		r.rep.Loop = LoopUnread
		r.miss(c, readErr(config.LoopFile, f.err), FixWriter)
		return
	case !f.found:
		r.rep.Loop = LoopMissing
		r.miss(c, config.LoopFile+" not found on "+r.repo.DefaultBranch, FixWriter)
		return
	}
	l, err := config.ParseLoop(f.data)
	if err != nil {
		r.rep.Loop = LoopInvalid
		r.miss(c, "does not pass chuck validate: "+oneLine(err.Error()), FixWriter)
		return
	}
	r.loop = l
	r.rep.Loop, r.rep.Builders = LoopParsed, l.Builders
	if r.opt.Chuck != nil {
		for _, name := range l.Builders {
			if b, ok := r.opt.Chuck.Builder(name); ok {
				r.builders = append(r.builders, b)
				r.lanes = append(r.lanes, b.BranchPrefix)
			}
		}
	}
	var problems []string
	if r.opt.Chuck != nil {
		if err := r.opt.Chuck.CheckLoop(l); err != nil {
			problems = append(problems, oneLine(err.Error()))
		}
	}
	if l.DefaultBranch != r.repo.DefaultBranch {
		problems = append(problems, fmt.Sprintf("default_branch is %q, the repo's is %q", l.DefaultBranch, r.repo.DefaultBranch))
	}
	if len(problems) > 0 {
		r.miss(c, strings.Join(problems, "; "), FixWriter)
		return
	}
	r.pass(c, "passes chuck validate")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (r *run) tagLock() {
	var tags, unsure []string
	for _, typ := range []string{"creation", "update", "deletion"} {
		if _, ok := r.rulesFor(typ, "tag", "refs/tags/doctor-probe"); !ok {
			tags = append(tags, typ)
		} else if g := r.lockGap("tag", typ); g != "" {
			unsure = append(unsure, g)
		}
	}
	switch {
	case len(tags) > 0:
		r.miss("tag lock", "tags are not locked against "+strings.Join(tags, ", "), FixAdmin)
	case len(unsure) > 0:
		r.add("tag lock", Review, strings.Join(unsure, "; "), FixAdmin)
	default:
		r.pass("tag lock", "")
	}
}
