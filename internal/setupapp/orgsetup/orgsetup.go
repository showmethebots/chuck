// Package orgsetup is `chuck repo org-setup` (#114): the one-time change to
// an org that lets one custom property pick each repo's merge gate.
//
// It reads, plans and applies through an API, which in production is the
// setup App's client, so every call is the person's own. A repo nobody
// touched has merge-gate=owner and stays on the owner-reviewed gate.
package orgsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	// Property is the org custom property that picks a repo's gate.
	Property = "merge-gate"
	// GateName is the org ruleset for merge-gate=chuck.
	GateName = "chuck gate"

	valueOwner = "owner"
	valueChuck = "chuck"

	// actionsAppID is the source of a GitHub Actions check run.
	actionsAppID = 15368
	// adminRoleID is GitHub's repository admin role.
	adminRoleID = 5

	loopContext = "chuck/loop"
)

// API calls GitHub's REST API: *setupapp.Client. A status outside 2xx is a
// *setupapp.APIError.
type API interface {
	Do(ctx context.Context, method, path string, in, out any) error
}

// Options is what org-setup needs to know.
type Options struct {
	Org string
	// ChuckAppID is the only source chuck/loop counts from.
	ChuckAppID int64
	// CIJob is the check every chuck-gated repo must pass, from GitHub
	// Actions.
	CIJob string
	// OwnerRuleset is the id of the owner-reviewed ruleset to retarget; 0
	// finds it by its rules.
	OwnerRuleset int64
}

// Change is one write.
type Change struct {
	Title  string
	Method string
	Path   string
	// Before is what GitHub holds now; nil when the write makes it.
	Before any
	Body   map[string]any
	// Kept is the required checks the write keeps that this run did not ask
	// for.
	Kept []string
}

// Plan is every write org-setup would make, in the order it makes them: the
// property, then the gate that needs it, and only then the retarget, so no
// repo is ever left without a gate.
type Plan struct {
	Org     string
	Changes []Change
	// Uncovered is the repos the owner-reviewed ruleset does not bind
	// today, set only when it is being retargeted.
	Uncovered []string
	// Unmatched is the repos among those it does not bind whose default
	// branch its branch condition does not plainly name, so the retarget may
	// leave them outside it.
	Unmatched []string

	repos   []repo
	rules   map[string]string
	ownerID int64
}

type repo struct {
	Name          string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Archived      bool   `json:"archived"`
}

type object = map[string]any

// Read reads the org and returns what would change. It writes nothing.
func Read(ctx context.Context, api API, opt Options) (*Plan, error) {
	if opt.Org == "" || opt.CIJob == "" || opt.ChuckAppID <= 0 {
		return nil, errors.New("an org, a CI job name and chuck's App id are all needed")
	}
	if opt.CIJob == loopContext {
		return nil, fmt.Errorf("the CI job cannot be %s", loopContext)
	}
	p := &Plan{Org: opt.Org}
	org := "/orgs/" + url.PathEscape(opt.Org)

	prop, err := propertyChange(ctx, api, org)
	if err != nil {
		return nil, err
	}
	sets, err := orgRulesets(ctx, api, org)
	if err != nil {
		return nil, err
	}
	gate, err := gateChange(org, sets, opt)
	if err != nil {
		return nil, err
	}
	owner, ownerID, err := ownerChange(org, sets, opt.OwnerRuleset)
	if err != nil {
		return nil, err
	}
	p.ownerID = ownerID
	// Until the retarget, a repo the owner ruleset does not name may be
	// gated only by taking the default "chuck". Changing that default first
	// would leave it with no gate if the retarget then failed.
	if prop != nil && owner != nil {
		if before, ok := prop.Before.(object); ok && before["default_value"] == valueChuck {
			return nil, fmt.Errorf("the org property %s already defaults to %q and the owner-reviewed ruleset does not yet target by it; set its default to %q by hand, after checking which repos that leaves without a gate", Property, valueChuck, valueOwner)
		}
	}
	for _, c := range []*Change{prop, gate, owner} {
		if c != nil {
			p.Changes = append(p.Changes, *c)
		}
	}
	if len(p.Changes) == 0 {
		return p, nil
	}

	if p.repos, err = orgRepos(ctx, api, org); err != nil {
		return nil, err
	}
	p.rules = map[string]string{}
	for _, r := range p.repos {
		rules, bound, err := effectiveRules(ctx, api, r, ownerID)
		if err != nil {
			return nil, err
		}
		p.rules[r.Name] = rules
		switch {
		case owner == nil || bound:
		case namesBranch(owner.Body["conditions"].(object)["ref_name"], r.DefaultBranch):
			p.Uncovered = append(p.Uncovered, r.Name)
		default:
			p.Unmatched = append(p.Unmatched, r.Name)
		}
	}
	return p, nil
}

// namesBranch says whether a ref_name condition surely covers branch as a
// default branch: by name, with nothing excluded. Patterns are not matched,
// so what only a pattern covers is left for the person to check.
func namesBranch(refName any, branch string) bool {
	m, _ := refName.(object)
	include, _ := m["include"].([]any)
	exclude, _ := m["exclude"].([]any)
	return len(exclude) == 0 && slices.ContainsFunc(include, func(v any) bool {
		return v == "~ALL" || v == "~DEFAULT_BRANCH" || v == "refs/heads/"+branch
	})
}

func notFound(err error) bool {
	var s interface{ HTTPStatus() int }
	return errors.As(err, &s) && s.HTTPStatus() == http.StatusNotFound
}

func propertyChange(ctx context.Context, api API, org string) (*Change, error) {
	path := org + "/properties/schema/" + Property
	want := object{
		"value_type":         "single_select",
		"required":           true,
		"default_value":      valueOwner,
		"allowed_values":     []any{valueOwner, valueChuck},
		"values_editable_by": "org_actors",
	}
	var got object
	err := api.Do(ctx, http.MethodGet, path, nil, &got)
	switch {
	case notFound(err):
		got = nil
	case err != nil:
		return nil, err
	}
	c := &Change{Title: "Define the org property " + Property, Method: http.MethodPut, Path: path, Body: want}
	if got != nil {
		// A repo carrying a third value would match neither gate, and what
		// GitHub does to it when the value is removed is not ours to guess.
		values, _ := got["allowed_values"].([]any)
		extra := slices.ContainsFunc(values, func(v any) bool { return v != valueOwner && v != valueChuck })
		if got["value_type"] != "single_select" || extra {
			return nil, fmt.Errorf("the org already has a %s property of another shape (type %v, values %v); change or delete it by hand first", Property, got["value_type"], got["allowed_values"])
		}
		seen := object{}
		for k, v := range got {
			seen[k] = v
		}
		// GitHub leaves it null for its default, which is org_actors.
		if seen["values_editable_by"] == nil {
			seen["values_editable_by"] = "org_actors"
		}
		if covers(want, seen) {
			return nil, nil
		}
		c.Title, c.Before = "Change the org property "+Property, got
	}
	want["description"] = "Which gate the default branch is held to (chuck)"
	return c, nil
}

func orgRulesets(ctx context.Context, api API, org string) ([]object, error) {
	var out []object
	for page := 1; ; page++ {
		var list []struct {
			ID         int64  `json:"id"`
			SourceType string `json:"source_type"`
		}
		if err := api.Do(ctx, http.MethodGet, fmt.Sprintf("%s/rulesets?per_page=100&page=%d", org, page), nil, &list); err != nil {
			return nil, err
		}
		for _, l := range list {
			// An enterprise's rulesets are listed too and are not ours.
			if l.SourceType != "" && l.SourceType != "Organization" {
				continue
			}
			var rs object
			if err := api.Do(ctx, http.MethodGet, fmt.Sprintf("%s/rulesets/%d", org, l.ID), nil, &rs); err != nil {
				return nil, err
			}
			out = append(out, rs)
		}
		if len(list) < 100 {
			return out, nil
		}
	}
}

func idOf(rs object) int64 {
	f, _ := rs["id"].(float64)
	return int64(f)
}

// onProperty is the conditions of a ruleset on the default branch of every
// repo whose merge-gate is value.
func onProperty(refName any, value string) object {
	return object{
		"ref_name": refName,
		"repository_property": object{
			"include": []any{object{"name": Property, "property_values": []any{value}, "source": "custom"}},
			"exclude": []any{},
		},
	}
}

func gateRules(opt Options) []any {
	return []any{
		object{"type": "pull_request", "parameters": object{
			"required_approving_review_count":   float64(0),
			"dismiss_stale_reviews_on_push":     true,
			"require_code_owner_review":         true,
			"require_last_push_approval":        false,
			"required_review_thread_resolution": false,
		}},
		object{"type": "required_status_checks", "parameters": object{
			"strict_required_status_checks_policy": false,
			"required_status_checks": []any{
				object{"context": opt.CIJob, "integration_id": float64(actionsAppID)},
				object{"context": loopContext, "integration_id": float64(opt.ChuckAppID)},
			},
		}},
		object{"type": "deletion"},
		object{"type": "non_fast_forward"},
	}
}

func gateChange(org string, sets []object, opt Options) (*Change, error) {
	var found []object
	for _, rs := range sets {
		if rs["name"] == GateName {
			found = append(found, rs)
		}
	}
	if len(found) > 1 {
		return nil, fmt.Errorf("the org has %d rulesets named %q; delete all but one", len(found), GateName)
	}
	want := object{
		"name":        GateName,
		"target":      "branch",
		"enforcement": "active",
		"bypass_actors": []any{object{
			"actor_id": float64(adminRoleID), "actor_type": "RepositoryRole", "bypass_mode": "pull_request",
		}},
		"conditions": onProperty(object{"include": []any{"~DEFAULT_BRANCH"}, "exclude": []any{}}, valueChuck),
		"rules":      gateRules(opt),
	}
	if len(found) == 0 {
		return &Change{Title: "Create the org ruleset " + GateName, Method: http.MethodPost, Path: org + "/rulesets", Body: want}, nil
	}
	got := found[0]
	if got["target"] != "branch" {
		return nil, fmt.Errorf("the org ruleset %q does not target branches; delete it first", GateName)
	}
	// A rule or required check someone added stays, as do settings inside our
	// rules that the gate does not set, and thread resolution or the strict
	// check policy turned on. Approval settings are reset: chuck merges with
	// no approval, and doctor misses a gate that asks for one.
	kept := keepStricter(want["rules"].([]any), got["rules"])
	have, _ := got["rules"].([]any)
	var ours, added []any
	for _, r := range have {
		m, _ := r.(object)
		if slices.ContainsFunc(want["rules"].([]any), func(w any) bool { return w.(object)["type"] == m["type"] }) {
			ours = append(ours, r)
		} else {
			added = append(added, r)
		}
	}
	seen := object{}
	for k, v := range got {
		seen[k] = v
	}
	seen["rules"] = ours
	if covers(want, seen) {
		return nil, nil
	}
	want["rules"] = append(want["rules"].([]any), added...)
	return &Change{
		Title: "Change the org ruleset " + GateName, Method: http.MethodPut,
		Path: fmt.Sprintf("%s/rulesets/%d", org, idOf(got)), Before: got, Body: want,
		Kept: kept,
	}, nil
}

// keepStricter completes want, the gate's rules, with what have, the rules
// GitHub holds, sets beyond ours: a PUT replaces a rule's parameters whole,
// so one left out would be lost. It returns the required checks it kept.
func keepStricter(want []any, have any) (kept []string) {
	rules, _ := have.([]any)
	for _, w := range want {
		rule := w.(object)
		ours, _ := rule["parameters"].(object)
		if ours == nil {
			continue
		}
		var theirs object
		for _, r := range rules {
			if m, _ := r.(object); m["type"] == rule["type"] {
				theirs, _ = m["parameters"].(object)
			}
		}
		for k, v := range theirs {
			switch mine, set := ours[k]; {
			case !set:
				ours[k] = v
			// Off in our gate, and stricter on.
			case mine == false && v == true && (k == "required_review_thread_resolution" || k == "strict_required_status_checks_policy"):
				ours[k] = true
			case k == "required_status_checks":
				list, _ := v.([]any)
				for _, c := range list {
					m, _ := c.(object)
					// Ours by name are held to our source, whatever GitHub has.
					if !slices.ContainsFunc(mine.([]any), func(o any) bool { return o.(object)["context"] == m["context"] }) {
						ours[k] = append(ours[k].([]any), c)
						kept = append(kept, fmt.Sprint(m["context"]))
					}
				}
			}
		}
	}
	return kept
}

// ownerReviewed says whether rs holds the owner-reviewed gate.
func ownerReviewed(rs object) bool {
	rules, _ := rs["rules"].([]any)
	for _, r := range rules {
		m, _ := r.(object)
		p, _ := m["parameters"].(object)
		n, _ := p["required_approving_review_count"].(float64)
		if m["type"] == "pull_request" && n >= 1 && p["require_code_owner_review"] == true && p["require_last_push_approval"] == true {
			return true
		}
	}
	return false
}

// ownerChange retargets the owner-reviewed ruleset by property. Only its
// conditions are sent, so GitHub leaves the rest of it as it is.
func ownerChange(org string, sets []object, id int64) (*Change, int64, error) {
	var found []object
	var names []string
	for _, rs := range sets {
		match := idOf(rs) == id
		if id == 0 {
			match = rs["name"] != GateName && rs["target"] == "branch" && rs["enforcement"] == "active" && ownerReviewed(rs)
		}
		if match {
			found = append(found, rs)
			names = append(names, fmt.Sprintf("%v (%d)", rs["name"], idOf(rs)))
		}
	}
	switch {
	case len(found) == 0 && id != 0:
		return nil, 0, fmt.Errorf("no org ruleset has id %d (--owner-ruleset)", id)
	case len(found) == 0:
		return nil, 0, errors.New("no org ruleset holds the owner-reviewed gate (one approval, code owner, last push); name it with --owner-ruleset")
	case len(found) > 1:
		return nil, 0, fmt.Errorf("more than one org ruleset holds the owner-reviewed gate: %s; name one with --owner-ruleset", strings.Join(names, ", "))
	}
	rs := found[0]
	// Retargeting one that does not enforce this gate would gate nothing.
	if rs["target"] != "branch" || rs["enforcement"] != "active" || !ownerReviewed(rs) {
		return nil, 0, fmt.Errorf("ruleset %s is not an active branch ruleset holding the owner-reviewed gate", names[0])
	}
	cond, _ := rs["conditions"].(object)
	ref, _ := cond["ref_name"].(object)
	if ref == nil {
		return nil, 0, fmt.Errorf("ruleset %s has no ref_name condition", names[0])
	}
	want := onProperty(ref, valueOwner)
	if covers(want, cond) {
		return nil, idOf(rs), nil
	}
	return &Change{
		Title:  fmt.Sprintf("Retarget the org ruleset %v to %s=%s", rs["name"], Property, valueOwner),
		Method: http.MethodPut, Path: fmt.Sprintf("%s/rulesets/%d", org, idOf(rs)),
		Before: rs, Body: object{"conditions": want},
	}, idOf(rs), nil
}

// covers says whether got holds everything want says. GitHub adds fields
// of its own, which do not count; a list must have the same members, in any
// order.
func covers(want, got any) bool {
	switch w := want.(type) {
	case object:
		g, ok := got.(object)
		if !ok {
			return false
		}
		for k, v := range w {
			if !covers(v, g[k]) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok && got != nil || len(g) != len(w) {
			return false
		}
		used := make([]bool, len(g))
		for _, v := range w {
			i := 0
			for ; i < len(g); i++ {
				if !used[i] && covers(v, g[i]) {
					break
				}
			}
			if i == len(g) {
				return false
			}
			used[i] = true
		}
		return true
	default:
		return want == got
	}
}

func orgRepos(ctx context.Context, api API, org string) ([]repo, error) {
	var out []repo
	for page := 1; ; page++ {
		var list []repo
		if err := api.Do(ctx, http.MethodGet, fmt.Sprintf("%s/repos?type=all&per_page=100&page=%d", org, page), nil, &list); err != nil {
			return nil, err
		}
		for _, r := range list {
			// An archived repo takes no merge.
			if !r.Archived {
				out = append(out, r)
			}
		}
		if len(list) < 100 {
			return out, nil
		}
	}
}

// effectiveRules is the rules that bind r's default branch, in a form that
// compares, and whether ruleset ownerID is among them.
func effectiveRules(ctx context.Context, api API, r repo, ownerID int64) (string, bool, error) {
	owner, name, _ := strings.Cut(r.Name, "/")
	var all []string
	bound := false
	for page := 1; ; page++ {
		var rules []struct {
			Type       string `json:"type"`
			RulesetID  int64  `json:"ruleset_id"`
			Parameters any    `json:"parameters"`
		}
		path := fmt.Sprintf("/repos/%s/%s/rules/branches/%s?per_page=100&page=%d",
			url.PathEscape(owner), url.PathEscape(name), url.PathEscape(r.DefaultBranch), page)
		if err := api.Do(ctx, http.MethodGet, path, nil, &rules); err != nil {
			return "", false, fmt.Errorf("rules of %s: %w", r.Name, err)
		}
		for _, rule := range rules {
			b, err := json.Marshal(rule)
			if err != nil {
				return "", false, err
			}
			all = append(all, string(b))
			bound = bound || rule.RulesetID == ownerID
		}
		if len(rules) < 100 {
			slices.Sort(all)
			return strings.Join(all, "\n"), bound, nil
		}
	}
}

// Print writes every change, with what it replaces.
func (p *Plan) Print(w io.Writer) {
	if len(p.Changes) == 0 {
		_, _ = fmt.Fprintf(w, "%s is already set up; nothing to change.\n", p.Org)
		return
	}
	for i, c := range p.Changes {
		_, _ = fmt.Fprintf(w, "%d. %s\n   %s %s\n", i+1, c.Title, c.Method, c.Path)
		if c.Before != nil {
			_, _ = fmt.Fprintf(w, "   now:\n   %s\n", indent(c.Before))
		}
		_, _ = fmt.Fprintf(w, "   sends:\n   %s\n\n", indent(c.Body))
		if len(c.Kept) > 0 {
			_, _ = fmt.Fprintf(w, "   keeps these required checks too: %q\n   Remove any you do not want in the ruleset's settings, such as an earlier --ci-job.\n\n", c.Kept)
		}
	}
	if len(p.Uncovered) > 0 {
		_, _ = fmt.Fprintf(w, "The owner-reviewed ruleset does not bind these repos today and will, unless their %s is %s:\n  %s\n",
			Property, valueChuck, strings.Join(p.Uncovered, "\n  "))
	}
	if len(p.Unmatched) > 0 {
		_, _ = fmt.Fprintf(w, "Its branch condition may not match the default branch of these, which it does not bind today. Check each; they may stay without this gate:\n  %s\n",
			strings.Join(p.Unmatched, "\n  "))
	}
}

func indent(v any) string {
	b, err := json.MarshalIndent(v, "   ", "  ")
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// Before is what the plan's writes replace, to save before making them.
func (p *Plan) Before() ([]byte, error) {
	type entry struct {
		Change string `json:"change"`
		Method string `json:"method"`
		Path   string `json:"path"`
		// Before is null for something that did not exist.
		Before any `json:"before"`
	}
	out := struct {
		Org     string  `json:"org"`
		Changes []entry `json:"changes"`
	}{Org: p.Org}
	for _, c := range p.Changes {
		out.Changes = append(out.Changes, entry{c.Title, c.Method, c.Path, c.Before})
	}
	return json.MarshalIndent(out, "", "  ")
}

// Apply saves the before-state and then makes the plan's writes in order,
// stopping at the first that fails. It returns the repos whose effective
// rules changed, which the caller checks with doctor, also after a failure
// part way.
func (p *Plan) Apply(ctx context.Context, api API, save func([]byte) error, log io.Writer) (changed []string, err error) {
	if len(p.Changes) == 0 {
		return nil, nil
	}
	b, err := p.Before()
	if err != nil {
		return nil, err
	}
	if err := save(b); err != nil {
		return nil, fmt.Errorf("nothing was changed: saving the before-state: %w", err)
	}
	defer func() {
		for _, r := range p.repos {
			rules, _, rerr := effectiveRules(ctx, api, r, p.ownerID)
			// One that cannot be read may have changed, so it is checked.
			if rerr != nil || rules != p.rules[r.Name] {
				changed = append(changed, r.Name)
			}
		}
	}()
	for _, c := range p.Changes {
		if err := api.Do(ctx, c.Method, c.Path, c.Body, nil); err != nil {
			return nil, fmt.Errorf("%s: %w", c.Title, err)
		}
		_, _ = fmt.Fprintf(log, "done: %s\n", c.Title)
		if err := unchangedBeside(ctx, api, c); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// unchangedBeside checks that a write of conditions alone left the rest of
// the ruleset as it was.
func unchangedBeside(ctx context.Context, api API, c Change) error {
	before, ok := c.Before.(object)
	if !ok || len(c.Body) != 1 || c.Body["conditions"] == nil {
		return nil
	}
	var after object
	if err := api.Do(ctx, http.MethodGet, c.Path, nil, &after); err != nil {
		return fmt.Errorf("%s: reading it back: %w", c.Title, err)
	}
	for _, k := range []string{"name", "target", "enforcement", "rules", "bypass_actors"} {
		if !covers(before[k], after[k]) {
			return fmt.Errorf("%s: its %s changed too; put it back from the saved before-state", c.Title, k)
		}
	}
	return nil
}
