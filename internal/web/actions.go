package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// Actor applies a dashboard press. engine.Engine.Act is the one in
// production: the transition table decides whether the press fits the
// item's state, so a stale page can never double-launch.
type Actor interface {
	Act(ctx context.Context, repoID int64, kind string, number int, a loop.DashboardInput) (loop.Result, error)
}

// button is one action form on a page. Every field is a fixed value or
// one chuck stored, never request text.
type button struct {
	Action  loop.DashboardAction
	Label   string
	Stage   string // run_stage
	SHA     string // approve_merge
	Confirm string // chuck.js asks this before sending; "" sends at once
}

// itemButtons are the actions the spec lists for an item, offered only in
// the states where the transition table would take them. The table still
// decides: this only keeps buttons that cannot work off the page.
func itemButtons(rp memory.Repo, it memory.Item, open *memory.Run, reviewedSHA string) []button {
	if !rp.Enabled {
		return nil
	}
	var bs []button
	switch loop.State(it.State) {
	case loop.StateAwaitingApproval:
		if it.Kind == memory.KindIssue {
			bs = append(bs, button{Action: loop.ActionApprove, Label: "Approve criteria"})
		}
	case loop.StateAwaitingMerge:
		if it.Kind == memory.KindPR && reviewedSHA != "" {
			bs = append(bs, button{Action: loop.ActionApproveMerge, Label: "Approve merge of " + shortSHA(reviewedSHA),
				SHA: reviewedSHA, Confirm: "Approve merging " + shortSHA(reviewedSHA) + "? This sets chuck/loop to success and merges the PR."})
		}
	case loop.StateAwaitingProdApproval:
		bs = append(bs, button{Action: loop.ActionPromote, Label: "Promote to production",
			Confirm: "Dispatch the production deploy?"})
	case loop.StateNeedsHuman:
		// A state #73 removed (sweep) is refused by the table, so no button.
		if it.EscalatedFrom != "" && slices.Contains(loop.States, loop.State(it.EscalatedFrom)) && open == nil {
			to := it.EscalatedFrom
			if to == string(loop.StateMerging) {
				to = string(loop.StateAwaitingMerge)
			}
			bs = append(bs, button{Action: loop.ActionRequeue, Label: "Re-queue to " + to})
		}
		bs = append(bs, button{Action: loop.ActionCloseOut, Label: "Close out",
			Confirm: "Close this item out of the loop?"})
	}
	// A stage #73 removed (build, sweep) can never run again.
	if it.PendingStage != "" && slices.Contains(config.Stages, config.Stage(it.PendingStage)) {
		bs = append(bs, button{Action: loop.ActionRunStage, Label: "Run " + it.PendingStage, Stage: it.PendingStage})
	}
	return bs
}

// openRunOf is the item's run that has not ended, if any.
func openRunOf(runs []memory.Run) *memory.Run {
	for i := range runs {
		if runs[i].Status == memory.RunLaunching || runs[i].Status == memory.RunRunning {
			return &runs[i]
		}
	}
	return nil
}

// reviewedSHAOf is the head the newest review verdict reviewed: the only
// sha Approve merge can name, since the table also requires it be the
// PR's head.
func reviewedSHAOf(runs []memory.Run) string {
	var best *memory.Run
	for i := range runs {
		r := &runs[i]
		if r.Stage == string(config.StageReview) && r.VerdictJSON != "" && (best == nil || r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return ""
	}
	v, err := loop.ParseVerdict(config.StageReview, []byte(best.VerdictJSON))
	if err != nil || v.Review == nil {
		return ""
	}
	return v.Review.ReviewedSHA
}

// act is an item's form posts, from its page or its row on the repo
// page. The item is found by path; only the action, its stage, sha or
// run, and back=repo (an allowlist, not a URL) come from the form.
func (p *Pages) act(w http.ResponseWriter, r *http.Request) {
	rp, err := p.repoFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n <= 0 {
		http.NotFound(w, r)
		return
	}
	it, err := p.itemByNumber(r, rp, n)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	in := loop.DashboardInput{Action: loop.DashboardAction(r.PostFormValue("action"))}
	switch in.Action {
	case loop.ActionApprove, loop.ActionPromote, loop.ActionRequeue, loop.ActionCloseOut, loop.ActionCancelRun:
	case loop.ActionRunStage:
		in.Stage = config.Stage(r.PostFormValue("stage"))
		if in.Stage == "" {
			http.Error(w, "run_stage needs a stage", http.StatusBadRequest)
			return
		}
	case loop.ActionApproveMerge:
		in.SHA = r.PostFormValue("sha")
		if in.SHA == "" {
			http.Error(w, "approve_merge needs a sha", http.StatusBadRequest)
			return
		}
	default:
		// Start intake has its own route; anything else is not an action.
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if in.Action == loop.ActionCancelRun {
		if in.RunID, err = strconv.ParseInt(r.PostFormValue("run"), 10, 64); err != nil || in.RunID <= 0 {
			http.Error(w, "cancel_run needs a run", http.StatusBadRequest)
			return
		}
	}
	back := itemPath(rp, it.Number)
	if r.PostFormValue("back") == "repo" {
		back = repoPath(rp)
	}
	p.press(w, r, rp, it.Kind, it.Number, in, back)
}

// cancel is Cancel on a run page or in the home page's running list. The
// run is named in the path; Transition refuses it if it is no longer the
// item's open run.
func (p *Pages) cancel(w http.ResponseWriter, r *http.Request) {
	rp, it, run, err := p.runFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	back := fmt.Sprintf("/r/%s/%s/runs/%d", url.PathEscape(rp.Owner), url.PathEscape(rp.Name), run.ID)
	if r.PostFormValue("back") == "home" {
		back = "/"
	}
	p.press(w, r, rp, it.Kind, it.Number, loop.DashboardInput{Action: loop.ActionCancelRun, RunID: run.ID}, back)
}

// intake is Start intake for an issue that may not be in the loop yet.
func (p *Pages) intake(w http.ResponseWriter, r *http.Request) {
	rp, err := p.repoFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("number")), "#"))
	if err != nil || n <= 0 {
		http.Error(w, "start intake needs an issue number", http.StatusBadRequest)
		return
	}
	// A PR in the loop shares the issue numbering: intake on its number
	// would add an issue item that hides the PR's page.
	switch _, err := p.Store.ItemByNumber(r.Context(), rp.ID, memory.KindPR, n); {
	case err == nil:
		http.Redirect(w, r, itemPath(rp, n)+"?refused=1", http.StatusSeeOther)
		return
	case !errors.Is(err, memory.ErrNotFound):
		p.fail(w, r, err)
		return
	}
	p.press(w, r, rp, memory.KindIssue, n,
		loop.DashboardInput{Action: loop.ActionStartIntake, Number: n}, itemPath(rp, n))
}

// press applies one action as the session's user and sends the browser
// back to the page it came from. A press the table refuses (a stale page,
// or a state that has moved) changes nothing and the page reloads with a
// notice and the current state.
func (p *Pages) press(w http.ResponseWriter, r *http.Request, rp memory.Repo, kind string, number int, in loop.DashboardInput, back string) {
	sess, _ := SessionFrom(r.Context())
	in.Actor, in.ActorID = sess.Login, sess.UserID
	refused := !rp.Enabled
	if !refused {
		res, err := p.Actions.Act(r.Context(), rp.ID, kind, number, in)
		if err != nil {
			p.Log.Error("dashboard action failed", "action", in.Action, "repo", rp.Owner+"/"+rp.Name,
				"number", number, "login", sess.Login, "err", err)
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		refused = len(res.Changes) == 0 && len(res.Effects) == 0
		p.Log.Info("dashboard action", "action", in.Action, "repo", rp.Owner+"/"+rp.Name, "number", number,
			"login", sess.Login, "refused", refused, "reason", res.Reason)
	} else {
		p.Log.Info("dashboard action refused: repo is read-only", "action", in.Action,
			"repo", rp.Owner+"/"+rp.Name, "login", sess.Login)
	}
	if refused {
		back += "?refused=1"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func repoPath(rp memory.Repo) string {
	return fmt.Sprintf("/r/%s/%s", url.PathEscape(rp.Owner), url.PathEscape(rp.Name))
}

func itemPath(rp memory.Repo, n int) string {
	return fmt.Sprintf("/r/%s/%s/i/%d", url.PathEscape(rp.Owner), url.PathEscape(rp.Name), n)
}

// itemByNumber finds item n: issues and PRs share GitHub's numbering, so
// at most one matches.
func (p *Pages) itemByNumber(r *http.Request, rp memory.Repo, n int) (memory.Item, error) {
	it, err := p.Store.ItemByNumber(r.Context(), rp.ID, memory.KindIssue, n)
	if errors.Is(err, memory.ErrNotFound) {
		it, err = p.Store.ItemByNumber(r.Context(), rp.ID, memory.KindPR, n)
	}
	return it, err
}
