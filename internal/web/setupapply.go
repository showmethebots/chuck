package web

// Applying a Set up plan (#142), or a Create one (#143). Apply takes a step-up
// to chuck-setup, and repoadd writes only if GitHub still gives the plan the
// page showed. The same sign-in then reads the repo with doctor, and is
// revoked.

import (
	"context"
	"errors"
	"net/http"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

// applied is how one apply went.
type applied struct {
	Result repoadd.Result
	// Why says why nothing was applied; "" when a step was tried.
	Why string
	// Changed says it was because the repo no longer matched the plan.
	Changed bool
	// Failed says a step did not finish.
	Failed bool
	// Made says the repo is there. A Create that did not get that far has
	// none.
	Made bool
	// Rows is doctor's table of the repo read after the apply, nil when the
	// repo was not read.
	Rows []doctor.Row
}

// applyPlan is the button on the plan page.
func (p *Pages) applyPlan(kind planKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, repo, ok := setupTarget(w, r)
		if !ok {
			return
		}
		at := kind.at(owner, repo)
		sess, _ := SessionFrom(r.Context())
		k := keyFor(sess.UserID, owner, repo, kind)
		shown, ok := p.keptPlan(k)
		if !p.canSetup() || !ok || shown.Plan == nil || !shown.Plan.Changes() {
			http.Redirect(w, r, kind.form(owner, repo), http.StatusSeeOther)
			return
		}
		if r.PostFormValue("plan") != shown.ID {
			// A later Show plan replaced the one on the pressed page.
			http.Redirect(w, r, at+"/plan?newer=1", http.StatusSeeOther)
			return
		}
		opt, userID := p.Survey, sess.UserID
		opt.CodeOwner = sess.Login
		plan, cfg := shown.Plan, p.Survey.Chuck
		there := kind == setUp || plan.Exists
		// The apply and the answer to it run one after the other, in the
		// callback's goroutine.
		var out *applied
		p.auth.BeginSetup(w, r, func(ctx context.Context, c *setupapp.Client) error {
			rd := repoadd.Reader(c)
			var res repoadd.Result
			var err error
			if kind == create {
				res, err = repoadd.ApplyNew(ctx, rd, c, cfg, plan, func(repoadd.Step) {})
			} else {
				res, err = repoadd.Apply(ctx, rd, c, cfg, plan)
			}
			out = &applied{Result: res, Failed: err != nil, Made: there}
			if len(res.Steps) == 0 && err != nil {
				out.Changed = errors.Is(err, repoadd.ErrChanged)
				out.Why = noApply(err)
				return err
			}
			// The first step of a Create is the repo itself.
			out.Made = there || res.Steps[0].State == repoadd.StepDone
			if out.Made {
				out.Rows = p.readAfter(ctx, rd, userID, plan.Owner, plan.Repo, opt)
			}
			return err
		}, func(w http.ResponseWriter, r *http.Request, err error) {
			notRevoked := errors.Is(err, setupapp.ErrNotRevoked)
			if out == nil {
				// The sign-in did not get as far as the apply.
				out = &applied{Failed: true, Made: there, Why: noApply(nil)}
				if errors.Is(err, errSetupStopping) {
					out.Why = "chuck was restarting. Try again."
				}
			}
			p.keepPlan(k, &shownPlan{Applied: out, Fields: shown.Fields, NotRevoked: notRevoked})
			http.Redirect(w, r, at+"/result", http.StatusSeeOther)
		})
	}
}

// noApply says why an apply wrote nothing. err is nil when the sign-in never
// got as far as reading the repo.
func noApply(err error) string {
	var refused *repoadd.Refusal
	switch {
	case err == nil:
		return "GitHub did not sign you in as the person signed in to chuck."
	case errors.Is(err, repoadd.ErrChanged):
		return "The repo changed after that plan was shown. Review a new plan."
	case errors.As(err, &refused):
		return "chuck cannot set this repo up: " + clip(300, refused.Error()) + "."
	}
	return noPlan(err)
}

// readAfter reads the repo with doctor and saves the result for userID, as a
// refresh does. A repo it could not read keeps no earlier result.
func (p *Pages) readAfter(ctx context.Context, rd doctor.Reader, userID int64, owner, repo string, opt doctor.SurveyOptions) []doctor.Row {
	seen := doctor.ReadOne(ctx, rd, owner, repo, opt)
	check, err := checkOf(seen)
	if err == nil {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		defer cancel()
		err = p.Store.SaveRepoCheck(sctx, userID, check, p.now())
	}
	if err != nil {
		p.Log.Error("setup: the read after an apply was not saved", "repo", owner+"/"+repo, "err", err)
	}
	if seen.Report == nil {
		return nil
	}
	return seen.Report.Rows
}

// resultPage shows how the last apply went.
func (p *Pages) resultPage(kind planKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, repo, ok := setupTarget(w, r)
		if !ok {
			return
		}
		sess, _ := SessionFrom(r.Context())
		shown, ok := p.keptPlan(keyFor(sess.UserID, owner, repo, kind))
		if !ok || shown.Applied == nil {
			http.Redirect(w, r, kind.form(owner, repo), http.StatusSeeOther)
			return
		}
		title := "Set up "
		if kind == create {
			title = "Create "
		}
		p.render(w, r, string(kind)+"result", title+owner+"/"+repo, map[string]any{
			"Owner": owner, "Name": repo, "NotRevoked": shown.NotRevoked,
			"A": shown.Applied, "F": shown.Fields,
		})
	}
}
