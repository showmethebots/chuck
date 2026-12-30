package web

// The Create form: a new repo that is ready for chuck from its first commit
// (#143). Showing the plan and creating the repo each take a step-up to
// chuck-setup, like Set up, whose plan and result handlers this shares
// (setupform.go, setupapply.go). repoadd's BuildNew and ApplyNew are the
// engine, as they are for `chuck repo new`.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

const createPath = "/repos/new"

// The Create form's fields besides repoadd's.
const (
	fieldOwner      = "owner"
	fieldVisibility = "visibility"
	// fieldFinish is set only by a button that names a repo already there,
	// with no commit.
	fieldFinish = "finish"
)

// What the repo a plan was asked for holds (shownPlan.Taken).
const (
	takenEmpty   = "empty"
	takenCommits = "commits"
)

func (p *Pages) renderCreate(w http.ResponseWriter, r *http.Request, owner, repo string, f setupFields, problems repoadd.Problems) {
	data := p.formData(owner, repo, f, problems)
	data["Create"] = true
	p.render(w, r, "create", "Create a repo", data)
}

// createPage is the empty form. The owner starts as the first organization
// chuck's App serves.
func (p *Pages) createPage(w http.ResponseWriter, r *http.Request) {
	owner := ""
	if c := p.Survey.Chuck; c != nil && len(c.Apps) > 0 {
		owner = c.Apps[0].Owner
	}
	f := fieldsFor(repoadd.Defaults())
	f.Visibility = repoadd.Private
	p.renderCreate(w, r, owner, "", f, nil)
}

// showCreatePlan is the Create form's Show plan button.
func (p *Pages) showCreatePlan(w http.ResponseWriter, r *http.Request) {
	f := readFields(r)
	f.Visibility = r.PostFormValue(fieldVisibility)
	owner := strings.TrimSpace(r.PostFormValue(fieldOwner))
	repo := strings.TrimSpace(r.PostFormValue(repoadd.FieldName))
	if !p.canSetup() {
		p.renderCreate(w, r, owner, repo, f, nil)
		return
	}
	s, cfg := f.settings(), p.Survey.Chuck
	problems := s.CheckNew(cfg, repo)
	if !ownerNameRe.MatchString(owner) {
		problems[fieldOwner] = "Name the GitHub organization the repo is for."
	}
	if f.Visibility != repoadd.Private && f.Visibility != repoadd.Public {
		problems[fieldVisibility] = "Choose private or public."
	}
	if len(problems) > 0 {
		p.renderCreate(w, r, owner, repo, f, problems)
		return
	}
	finish := r.PostFormValue(fieldFinish) != ""
	sess, _ := SessionFrom(r.Context())
	k := keyFor(sess.UserID, owner, repo, create)
	p.keepPlan(k, nil)
	// As in showPlan, the reading and the answer run one after the other.
	shown := &shownPlan{ID: randomToken(), Fields: f}
	var buildErr error
	p.auth.BeginSetup(w, r, func(ctx context.Context, c *setupapp.Client) error {
		plan, err := repoadd.BuildNew(ctx, repoadd.Reader(c), cfg, owner, repo, s, f.Visibility == repoadd.Public)
		var refused *repoadd.Refusal
		switch {
		case errors.As(err, &refused) && refused.HasCommits:
			shown.Taken = takenCommits
		case err != nil:
			buildErr = err
		case plan.Exists && !finish:
			// Creating never touches a repo that is there. Finishing one a
			// creation left empty is asked for by name.
			shown.Taken = takenEmpty
		default:
			shown.Plan = plan
		}
		return err
	}, func(w http.ResponseWriter, r *http.Request, err error) {
		shown.NotRevoked = errors.Is(err, setupapp.ErrNotRevoked)
		if shown.Plan == nil && shown.Taken == "" {
			shown.Why = noPlan(buildErr)
		}
		p.keepPlan(k, shown)
		http.Redirect(w, r, create.at(owner, repo)+"/plan", http.StatusSeeOther)
	})
}
