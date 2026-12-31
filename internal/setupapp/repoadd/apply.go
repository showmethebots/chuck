package repoadd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
)

// HeadBranch is the branch of the setup pull request. It is the same every
// time, so applying again finds the pull request instead of opening another.
const HeadBranch = "chuck-setup"

// Writer changes GitHub as the person applying. *setupapp.Client is one.
type Writer interface {
	Do(ctx context.Context, method, path string, in, out any) error
}

// ErrChanged is a repo that is no longer what the plan was made from.
// Nothing was written.
var ErrChanged = refuse("the repo changed after the plan was shown")

// How a step of an apply ended.
const (
	StepDone   = "done"
	StepFailed = "failed"
	StepNotRun = "not run"
)

// Step is one change of an apply.
type Step struct {
	Name, State string
	// Why is the failure, for a failed step.
	Why string
}

// Result is how far an apply got.
type Result struct {
	// Steps is every change the plan asked for, in order. It is empty when
	// the apply stopped before it wrote anything.
	Steps []Step
	// PR is the setup pull request's address, "" when the plan needs none
	// or the apply did not get that far.
	PR string
	// Seeded says a new repo's first commit is in (ApplyNew).
	Seeded bool
	// Unchanged says the apply only found the pull request open already,
	// holding these files. Updated says it was open and its branch moved.
	Unchanged, Updated bool
}

// applier is one apply in progress.
type applier struct {
	rd   doctor.Reader
	w    Writer
	plan *Plan
	base string // "/repos/{owner}/{repo}"
	// ids are the pinned labels' ids, those of new labels added as made.
	ids map[string]int64
	pr  string
	// found says the pull request was open already, moved that its branch
	// was written.
	found, moved bool
	// new pushes the first commit of a repo being created, and seeded says
	// it is in.
	new    Creator
	seeded bool
}

type step struct {
	name string
	run  func(context.Context) error
}

// Apply makes the changes shown names, as the person behind rd and w. It
// plans again first and writes nothing unless that plan is the one shown:
// otherwise it returns ErrChanged. It stops at the first step that fails,
// and applying a new plan then does what is left.
func Apply(ctx context.Context, rd doctor.Reader, w Writer, c *config.Chuck, shown *Plan) (Result, error) {
	now, err := Build(ctx, rd, c, shown.Owner, shown.Repo, shown.settings)
	if err != nil {
		return Result{}, err
	}
	if !reflect.DeepEqual(now, shown) {
		return Result{}, ErrChanged
	}
	a := newApplier(rd, w, now)

	var steps []step
	if n := len(now.Labels); n > 0 {
		steps = append(steps, step{fmt.Sprintf("Make %d %s", n, plural(n, "label")), a.makeLabels})
	}
	// The gate is set before the pull request: until that merges, CODEOWNERS
	// on the default branch is what it was, so the gate is no looser.
	if !now.AutoMergeOn {
		steps = append(steps, step{"Turn on Allow auto-merge", a.allowAutoMerge})
	}
	if now.GateBefore != now.GateAfter {
		steps = append(steps, step{"Set merge-gate to " + now.GateAfter, a.setGate(now.GateAfter)})
	}
	if len(now.Files) > 0 || len(now.Pins) > 0 {
		steps = append(steps, step{"Open the setup pull request", a.openPR})
	}

	var out Result
	out.Steps, err = runSteps(ctx, steps, func(Step) {})
	out.PR = a.pr
	out.Unchanged = err == nil && len(steps) == 1 && a.found && !a.moved
	out.Updated = err == nil && a.found && a.moved
	return out, err
}

func newApplier(rd doctor.Reader, w Writer, plan *Plan) *applier {
	a := &applier{
		rd: rd, w: w, plan: plan,
		base: "/repos/" + url.PathEscape(plan.Owner) + "/" + url.PathEscape(plan.Repo),
		ids:  map[string]int64{},
	}
	for name, id := range plan.options.Labels {
		a.ids[name] = id
	}
	return a
}

// runSteps runs steps until one fails, and calls said with how each ended.
func runSteps(ctx context.Context, steps []step, said func(Step)) (out []Step, err error) {
	for _, s := range steps {
		st := Step{Name: s.name, State: StepNotRun}
		if err == nil {
			st.State = StepDone
			if err = s.run(ctx); err != nil {
				st.State, st.Why = StepFailed, err.Error()
			}
		}
		out = append(out, st)
		said(st)
	}
	return out, err
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func (a *applier) makeLabels(ctx context.Context) error {
	for i, name := range a.plan.Labels {
		var made struct {
			ID int64 `json:"id"`
		}
		err := a.w.Do(ctx, http.MethodPost, a.base+"/labels", map[string]string{"name": name}, &made)
		// An org can give every new repo labels of its own.
		if statusOf(err) == http.StatusUnprocessableEntity {
			if e := a.w.Do(ctx, http.MethodGet, a.base+"/labels/"+url.PathEscape(name), nil, &made); e == nil {
				err = nil
			}
		}
		if err == nil && made.ID <= 0 && slices.Contains(a.plan.Pins, name) {
			err = errors.New("GitHub gave no id")
		}
		if err != nil {
			return fmt.Errorf("%d of %d made, then %s: %w", i, len(a.plan.Labels), name, err)
		}
		if slices.Contains(a.plan.Pins, name) {
			a.ids[name] = made.ID
		}
	}
	return nil
}

func (a *applier) allowAutoMerge(ctx context.Context) error {
	var r struct {
		AllowAutoMerge bool `json:"allow_auto_merge"`
	}
	if err := a.w.Do(ctx, http.MethodPatch, a.base, map[string]bool{"allow_auto_merge": true}, &r); err != nil {
		return err
	}
	// GitHub ignores the setting, without an error, where the plan the
	// repo is on does not have it.
	if !r.AllowAutoMerge {
		return errors.New("GitHub left it off: this repo cannot use auto-merge")
	}
	return nil
}

func (a *applier) setGate(gate string) func(context.Context) error {
	return func(ctx context.Context) error { return a.putGate(ctx, gate) }
}

func (a *applier) putGate(ctx context.Context, gate string) error {
	type value struct {
		Name  string `json:"property_name"`
		Value string `json:"value"`
	}
	return a.w.Do(ctx, http.MethodPatch, a.base+"/properties/values",
		map[string][]value{"properties": {{"merge-gate", gate}}}, nil)
}

// statusOf is the status GitHub refused a call with, or 0.
func statusOf(err error) int {
	var s interface{ HTTPStatus() int }
	if errors.As(err, &s) {
		return s.HTTPStatus()
	}
	return 0
}

// files is what the pull request holds: the plan's files, with the ids of
// the labels made added to loop.json.
func (a *applier) files() ([]File, error) {
	files := slices.Clone(a.plan.Files)
	if len(a.plan.Pins) == 0 {
		return files, nil
	}
	o := a.plan.options
	o.Labels = a.ids
	rendered, err := preset.Files(o)
	if err != nil {
		return nil, err
	}
	for _, f := range rendered {
		if f.Path != config.LoopFile {
			continue
		}
		i := slices.IndexFunc(files, func(x File) bool { return x.Path == f.Path })
		if i < 0 {
			files = append(files, File{Path: f.Path, New: string(f.Data)})
		} else {
			files[i].New = string(f.Data)
		}
	}
	return files, nil
}

// ref is the commit a branch is at, "" when there is no such branch.
func (a *applier) ref(ctx context.Context, branch string) (string, error) {
	var r struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := a.w.Do(ctx, http.MethodGet, a.base+"/git/ref/heads/"+escapeRef(branch), nil, &r)
	if statusOf(err) == http.StatusNotFound {
		return "", nil
	}
	if err == nil && r.Object.SHA == "" {
		err = errors.New("GitHub named no commit for " + branch)
	}
	return r.Object.SHA, err
}

func escapeRef(branch string) string {
	parts := strings.Split(branch, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (a *applier) commitOf(ctx context.Context, commit string) (tree, message string, err error) {
	var c struct {
		Message string `json:"message"`
		Tree    struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	err = a.w.Do(ctx, http.MethodGet, a.base+"/git/commits/"+url.PathEscape(commit), nil, &c)
	if err == nil && c.Tree.SHA == "" {
		err = errors.New("GitHub named no tree for " + commit)
	}
	return c.Tree.SHA, strings.TrimSpace(c.Message), err
}

// make posts one git object and returns its sha.
func (a *applier) make(ctx context.Context, kind string, in any) (string, error) {
	var out struct {
		SHA string `json:"sha"`
	}
	err := a.w.Do(ctx, http.MethodPost, a.base+"/git/"+kind, in, &out)
	if err == nil && out.SHA == "" {
		err = errors.New("GitHub returned no sha for the new " + kind)
	}
	return out.SHA, err
}

// pushFiles puts HeadBranch at the default branch's files plus the plan's.
// A branch already there keeps its history and is moved only forward, and
// anything else it held is left out, so the pull request holds only what
// the plan showed. The exception is an open pull request whose last commit no
// apply made: replacing that would undo someone's change, so it fails.
func (a *applier) pushFiles(ctx context.Context) error {
	files, err := a.files()
	if err != nil {
		return err
	}
	base, err := a.ref(ctx, a.plan.Branch)
	if err != nil {
		return err
	}
	if base == "" {
		return fmt.Errorf("the repo has no commit on %s yet: push one first", a.plan.Branch)
	}
	baseTree, _, err := a.commitOf(ctx, base)
	if err != nil {
		return err
	}
	type entry struct {
		Path    string `json:"path"`
		Mode    string `json:"mode"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	var entries []entry
	for _, f := range files {
		entries = append(entries, entry{f.Path, "100644", "blob", f.New})
	}
	tree, err := a.make(ctx, "trees", map[string]any{"base_tree": baseTree, "tree": entries})
	if err != nil {
		return err
	}
	head, err := a.ref(ctx, HeadBranch)
	if err != nil {
		return err
	}
	parents := []string{base}
	if head != "" {
		headTree, message, err := a.commitOf(ctx, head)
		if err != nil || headTree == tree {
			return err
		}
		if a.found && message != PRTitle {
			return errors.New("the pull request already open has a commit no setup made, which this would undo: merge it, or close it to start over")
		}
		if head != base {
			parents = []string{head, base}
		}
	}
	commit, err := a.make(ctx, "commits", map[string]any{"message": PRTitle, "tree": tree, "parents": parents})
	if err != nil {
		return err
	}
	a.moved = true
	if head == "" {
		return a.w.Do(ctx, http.MethodPost, a.base+"/git/refs",
			map[string]string{"ref": "refs/heads/" + HeadBranch, "sha": commit}, nil)
	}
	return a.w.Do(ctx, http.MethodPatch, a.base+"/git/refs/heads/"+HeadBranch,
		map[string]any{"sha": commit, "force": false}, nil)
}

// openPR pushes the files and opens the pull request unless one is open.
func (a *applier) openPR(ctx context.Context) error {
	type pull struct {
		URL string `json:"html_url"`
	}
	q := url.Values{"state": {"open"}, "head": {a.plan.Owner + ":" + HeadBranch}, "base": {a.plan.Branch}}
	var open []pull
	if err := a.w.Do(ctx, http.MethodGet, a.base+"/pulls?"+q.Encode(), nil, &open); err != nil {
		return err
	}
	if len(open) > 0 {
		a.pr, a.found = open[0].URL, true
	}
	if err := a.pushFiles(ctx); err != nil || a.found {
		return err
	}
	var made pull
	if err := a.w.Do(ctx, http.MethodPost, a.base+"/pulls", map[string]string{
		"title": a.plan.Title, "head": HeadBranch, "base": a.plan.Branch,
		"body": "Sets this repo up for chuck: the CI workflow, `.claude/loop.json`, CODEOWNERS, the vendored agent skills, and any agent file the repo lacked.\n\nOpened by chuck's setup, as the person who applied it.",
	}, &made); err != nil {
		return err
	}
	a.pr = made.URL
	return nil
}
