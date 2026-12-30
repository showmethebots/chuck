package web

// The Set up form for an existing repo and its plan (#141). The form renders
// from what chuck saved. Showing the plan reads GitHub, so it takes the same
// step-up to chuck-setup as Refresh: the person's token is used for one
// reading and revoked. Nothing in this file writes to GitHub; applying the
// plan is setupapply.go. Creating a new repo (#143, setupcreate.go) shares the
// plan and result pages.

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

// maxPlans bounds the plans held in memory.
const maxPlans = 32

var (
	ownerNameRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
	repoNameRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
)

// planKey is whose plan of which repo: a plan is shown only to the person
// whose sign-in read it.
type planKey struct {
	user int64
	repo string
	kind planKind
}

// planKind is what a plan does: set up a repo that is there, or create one.
type planKind string

const (
	setUp  planKind = "setup"
	create planKind = "create"
)

// at is where the pages of a plan of this kind for owner/repo are.
func (k planKind) at(owner, repo string) string {
	return "/repos/" + owner + "/" + repo + "/" + string(k)
}

// form is where such a plan is asked for.
func (k planKind) form(owner, repo string) string {
	if k == create {
		return createPath
	}
	return k.at(owner, repo)
}

// shownPlan is how the last Show plan press went, or the apply that followed.
type shownPlan struct {
	// Plan is nil when there is none to show, and Why says why.
	Plan *repoadd.Plan
	Why  string
	// Taken says there is none because the plan was asked of the wrong form:
	// the repo to create is there already (takenEmpty or takenCommits), or
	// the one to set up has no commit (takenEmpty).
	Taken      string
	NotRevoked bool
	// ID names this reading of the plan: Apply posts it, so that only the
	// plan on the pressed page runs.
	ID string
	// Fields is the form the plan was asked with.
	Fields setupFields
	// Applied is how an apply of the plan went, which replaces it.
	Applied *applied
	at      time.Time
}

func keyFor(user int64, owner, repo string, kind planKind) planKey {
	return planKey{user, strings.ToLower(owner + "/" + repo), kind}
}

// keepPlan holds p for k, or with nil drops what is held.
func (p *Pages) keepPlan(k planKey, s *shownPlan) {
	p.plansMu.Lock()
	defer p.plansMu.Unlock()
	delete(p.plans, k)
	if s == nil {
		return
	}
	if p.plans == nil {
		p.plans = map[planKey]shownPlan{}
	}
	for len(p.plans) >= maxPlans {
		var oldest planKey
		var at time.Time
		for key, v := range p.plans {
			if at.IsZero() || v.at.Before(at) {
				oldest, at = key, v.at
			}
		}
		delete(p.plans, oldest)
	}
	s.at = p.now()
	p.plans[k] = *s
}

func (p *Pages) keptPlan(k planKey) (shownPlan, bool) {
	p.plansMu.Lock()
	defer p.plansMu.Unlock()
	s, ok := p.plans[k]
	return s, ok
}

// setupTarget is the repo a setup route names; it answers 404 for a path
// that cannot be a repo.
func setupTarget(w http.ResponseWriter, r *http.Request) (owner, repo string, ok bool) {
	owner, repo = r.PathValue("owner"), r.PathValue("repo")
	if !ownerNameRe.MatchString(owner) || !repoNameRe.MatchString(repo) || repo == "." || repo == ".." {
		http.NotFound(w, r)
		return "", "", false
	}
	return owner, repo, true
}

// canSetup reports whether a plan can be asked for.
func (p *Pages) canSetup() bool { return p.canRefresh() && p.Survey.Chuck != nil }

// setupFields is the form as text, so that what was typed is shown again.
type setupFields struct {
	Stack, Test, Builder, Gate, Risk, IntakeModel, Model, WIP, Stale string
	Deploy                                                           bool
	// PrefilledStack is the stack whose test command Test was filled with.
	PrefilledStack string
	// Visibility is the new repo's; only the Create form has it.
	Visibility string
}

func fieldsFor(s repoadd.Settings) setupFields {
	return setupFields{
		Stack: string(s.Stack), Test: s.Test, Builder: s.Builder, Gate: s.Gate, Risk: strings.Join(s.Risk, "\n"),
		IntakeModel: s.IntakeModel, Model: s.Model, Deploy: s.Deploy,
		WIP: strconv.Itoa(s.WIP), Stale: strconv.Itoa(s.StaleHours), PrefilledStack: string(s.Stack),
	}
}

// readFields reads the posted form, moving the test command along with the
// stack when it was left as the old stack's.
func readFields(r *http.Request) setupFields {
	v := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	f := setupFields{
		Stack: v(repoadd.FieldStack), Test: v(repoadd.FieldTest), Builder: v(repoadd.FieldBuilder),
		Gate: v(repoadd.FieldGate), Risk: v(repoadd.FieldRisk), Deploy: v(repoadd.FieldDeploy) != "",
		IntakeModel: v(repoadd.FieldIntakeModel), Model: v(repoadd.FieldModel),
		WIP: v(repoadd.FieldWIP), Stale: v(repoadd.FieldStale), PrefilledStack: v("prefilled_stack"),
	}
	if f.Stack != f.PrefilledStack {
		if old := preset.TestCommand(preset.Stack(f.PrefilledStack)); old != "" && f.Test == old {
			f.Test = preset.TestCommand(preset.Stack(f.Stack))
		}
		f.PrefilledStack = f.Stack
	}
	return f
}

// settings is the fields as the engine takes them. A number that is not one
// becomes 0, which the engine refuses.
func (f setupFields) settings() repoadd.Settings {
	num := func(s string) int {
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0
		}
		return n
	}
	var risk []string
	for _, line := range strings.Split(f.Risk, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			risk = append(risk, line)
		}
	}
	return repoadd.Settings{
		Stack: preset.Stack(f.Stack), Test: f.Test, Builder: f.Builder, Gate: f.Gate, Risk: risk,
		Deploy: f.Deploy, IntakeModel: f.IntakeModel, Model: f.Model, WIP: num(f.WIP), StaleHours: num(f.Stale),
	}
}

func builderNames(c *config.Chuck) []string {
	var out []string
	if c != nil {
		for _, b := range c.Builders {
			out = append(out, b.Name)
		}
	}
	return out
}

func (p *Pages) renderSetup(w http.ResponseWriter, r *http.Request, owner, repo string, f setupFields, problems repoadd.Problems) {
	p.render(w, r, "setup", "Set up "+owner+"/"+repo, p.formData(owner, repo, f, problems))
}

var stacks = []preset.Stack{preset.Node, preset.Go, preset.Static}

// formData is what the Set up and the Create form both show.
func (p *Pages) formData(owner, repo string, f setupFields, problems repoadd.Problems) map[string]any {
	return map[string]any{
		"Owner": owner, "Name": repo, "F": f, "Problems": problems,
		"Builders": builderNames(p.Survey.Chuck), "CanSetup": p.canSetup(),
		"Stacks": stacks,
	}
}

// setupPage is the form, filled from the person's last refresh.
func (p *Pages) setupPage(w http.ResponseWriter, r *http.Request) {
	owner, repo, ok := setupTarget(w, r)
	if !ok {
		return
	}
	sess, _ := SessionFrom(r.Context())
	s := repoadd.Defaults()
	c, err := p.Store.RepoCheck(r.Context(), sess.UserID, owner, repo)
	switch {
	case errors.Is(err, memory.ErrNotFound):
	case err != nil:
		p.fail(w, r, err)
		return
	default:
		if test := preset.TestCommand(preset.Stack(c.Stack)); test != "" {
			s.Stack, s.Test = preset.Stack(c.Stack), test
		}
		// Only a repo with a loop.json has chosen these. Without one the
		// merge-gate is the org's default, not a choice.
		if c.LoopState == doctor.LoopParsed {
			if p.Survey.Chuck != nil && len(c.Builders) > 0 {
				if _, ok := p.Survey.Chuck.Builder(c.Builders[0]); ok {
					s.Builder = c.Builders[0]
				}
			}
			if c.MergeGate == repoadd.GateChuck || c.MergeGate == repoadd.GateOwner {
				s.Gate = c.MergeGate
			}
		}
	}
	p.renderSetup(w, r, owner, repo, fieldsFor(s), nil)
}

// showPlan is the Show plan button.
func (p *Pages) showPlan(w http.ResponseWriter, r *http.Request) {
	owner, repo, ok := setupTarget(w, r)
	if !ok {
		return
	}
	f := readFields(r)
	if !p.canSetup() {
		p.renderSetup(w, r, owner, repo, f, nil)
		return
	}
	s, cfg := f.settings(), p.Survey.Chuck
	if problems := s.Check(cfg); len(problems) > 0 {
		p.renderSetup(w, r, owner, repo, f, problems)
		return
	}
	sess, _ := SessionFrom(r.Context())
	k := keyFor(sess.UserID, owner, repo, setUp)
	// A sign-in left unfinished must not leave an older plan to be taken
	// for this one.
	p.keepPlan(k, nil)
	// The reading and the answer to it run one after the other, in the
	// callback's goroutine.
	var plan *repoadd.Plan
	var buildErr error
	p.auth.BeginSetup(w, r, func(ctx context.Context, c *setupapp.Client) error {
		plan, buildErr = repoadd.Build(ctx, repoadd.Reader(c), cfg, owner, repo, s)
		return buildErr
	}, func(w http.ResponseWriter, r *http.Request, err error) {
		shown := &shownPlan{Plan: plan, NotRevoked: errors.Is(err, setupapp.ErrNotRevoked), ID: randomToken(), Fields: f}
		var refused *repoadd.Refusal
		switch {
		case errors.As(buildErr, &refused) && refused.NoCommits:
			// Only the Create form can finish it, and it asks for this.
			shown.Taken, shown.Fields.Visibility = takenEmpty, refused.Visibility
		case plan == nil:
			shown.Why = noPlan(buildErr)
		}
		p.keepPlan(k, shown)
		http.Redirect(w, r, setUp.at(owner, repo)+"/plan", http.StatusSeeOther)
	})
}

// noPlan says why there is no plan. buildErr is nil when the sign-in never
// got as far as reading.
func noPlan(buildErr error) string {
	var se *doctor.StatusError
	var refused *repoadd.Refusal
	switch {
	case errors.As(buildErr, &refused):
		return "chuck cannot plan this repo: " + clip(300, refused.Error()) + "."
	case buildErr == nil:
		return "GitHub did not sign you in as the person signed in to chuck, so nothing was read."
	case errors.As(buildErr, &se):
		return "GitHub could not be read (" + se.Error() + ")."
	case errors.Is(buildErr, context.DeadlineExceeded), errors.Is(buildErr, context.Canceled):
		return "GitHub could not be read in time."
	}
	return "GitHub could not be read: " + clip(300, buildErr.Error())
}

type planFile struct {
	Path   string
	Exists bool
	Lines  []diffLine
}

// planSkill is a vendored skill file, which the page names without showing.
type planSkill struct {
	Path   string
	Exists bool
}

// planPage shows what the last Show plan press read.
func (p *Pages) planPage(kind planKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, repo, ok := setupTarget(w, r)
		if !ok {
			return
		}
		sess, _ := SessionFrom(r.Context())
		shown, ok := p.keptPlan(keyFor(sess.UserID, owner, repo, kind))
		if !ok {
			http.Redirect(w, r, kind.form(owner, repo), http.StatusSeeOther)
			return
		}
		if shown.Applied != nil {
			http.Redirect(w, r, kind.at(owner, repo)+"/result", http.StatusSeeOther)
			return
		}
		var files []planFile
		var skills []planSkill
		if shown.Plan != nil {
			for _, f := range shown.Plan.Files {
				if f.Vendored {
					skills = append(skills, planSkill{f.Path, f.Exists})
					continue
				}
				files = append(files, planFile{f.Path, f.Exists, lineDiff(f.Old, f.New)})
			}
		}
		p.render(w, r, string(kind)+"plan", "Plan for "+owner+"/"+repo, map[string]any{
			"Owner": owner, "Name": repo, "Shown": shown, "Plan": shown.Plan, "Files": files,
			"Skills": skills, "F": shown.Fields, "Create": kind == create,
			"CanApply": p.canSetup(), "Superseded": r.URL.Query().Has("newer"),
			"LoopFile": config.LoopFile, "Stacks": stacks,
		})
	}
}
