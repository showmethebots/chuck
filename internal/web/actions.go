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
	"unicode/utf8"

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

// actionApproveAll is Approve all on an approach (#113). It is the page's
// own: it signs in once and then applies loop.ActionApprove to each issue
// it labeled, so the transition table never sees it.
const actionApproveAll loop.DashboardAction = "approve_all"

// button is one action form on a page. Every field is a fixed value or
// one chuck stored, never request text.
type button struct {
	Action  loop.DashboardAction
	Label   string
	Stage   string // run_stage
	SHA     string // approve_merge
	Numbers string // approve_all: the issues its confirm named, in order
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
	case loop.StateReady, loop.StateUnstaffed:
		if it.Kind == memory.KindIssue {
			bs = append(bs, button{Action: loop.ActionUnapprove, Label: "Withdraw approval",
				Confirm: "Withdraw the approval? The issue goes back to waiting for approval."})
		}
	case loop.StateBuilding:
		if it.Kind == memory.KindIssue {
			who := it.Builder
			if who == "" {
				who = "its builder"
			}
			bs = append(bs, button{Action: loop.ActionRelease, Label: "Take it back from " + who,
				Confirm: "Take this issue back from " + who + "? It waits for you, still approved, and the next one in the queue starts. A PR " + who + " opens for it meanwhile stays out of the loop. If you re-queue it and it is assigned again, that PR must be marked ready again."})
		}
	case loop.StateAwaitingMerge:
		if it.Kind == memory.KindPR && reviewedSHA != "" {
			bs = append(bs, button{Action: loop.ActionApproveMerge, Label: "Approve merge of " + shortSHA(reviewedSHA),
				SHA: reviewedSHA, Confirm: "Approve merging " + shortSHA(reviewedSHA) + "? After a GitHub sign-in your approval goes on the PR as you, chuck/loop turns success and the PR merges."})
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
			label := "Re-queue to " + to
			if to == string(loop.StateValidating) {
				label = "Check it again" // #185: the press reruns the after-merge checks
			}
			bs = append(bs, button{Action: loop.ActionRequeue, Label: label})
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

// act is an item's form posts, from its page, its row on the repo page or
// its card on the inbox. The item is found by path; only the action, its
// stage, sha or run, and back=repo or back=home (an allowlist, not a URL)
// come from the form.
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
	case loop.ActionApprove, actionApproveAll, loop.ActionCloseApproach, loop.ActionUnapprove, loop.ActionRelease, loop.ActionPromote, loop.ActionRequeue, loop.ActionCloseOut, loop.ActionCancelRun:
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
	switch r.PostFormValue("back") {
	case "repo":
		back = repoPath(rp)
	case "home":
		back = "/"
	}
	switch in.Action {
	case loop.ActionApprove:
		p.approveAsYou(w, r, rp, it, back)
		return
	case actionApproveAll:
		p.approveAll(w, r, rp, it, back)
		return
	case loop.ActionApproveMerge:
		p.approveMergeAsYou(w, r, rp, it, in.SHA, back)
		return
	}
	p.press(w, r, rp, it.Kind, it.Number, in, back)
}

// approveAsYou is Approve criteria (#104): the label goes on as the
// person who pressed, through a fresh sign-in, and the approval is
// applied when it comes back (approved). An item that is not an issue
// waiting for approval in an enabled repo is refused here, before
// anything is sent to GitHub.
func (p *Pages) approveAsYou(w http.ResponseWriter, r *http.Request, rp memory.Repo, it memory.Item, back string) {
	ok := rp.Enabled && it.Kind == memory.KindIssue && loop.State(it.State) == loop.StateAwaitingApproval && p.auth != nil
	if ok {
		// A part of a plan intake is writing again (#169) waits for it.
		items, err := p.Store.Items(r.Context(), rp.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		b, err := p.briefer(r.Context(), rp.ID, items)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		ok = b.rereadOf(it) == 0
	}
	if !ok {
		sess, _ := SessionFrom(r.Context())
		p.Log.Info("dashboard action refused", "action", loop.ActionApprove, "repo", rp.Owner+"/"+rp.Name,
			"number", it.Number, "login", sess.Login, "state", it.State)
		note := movedOn(rp, it)
		if rp.Enabled && p.auth != nil && it.Kind == memory.KindIssue && loop.State(it.State) == loop.StateAwaitingApproval {
			note = refusal{Why: "Nothing changed: intake is writing this plan again, so its parts wait for it before they can be approved.",
				Do: "Approve once intake reports on the plan."}
		}
		p.refuse(w, r, back, note)
		return
	}
	p.auth.beginApproval(w, r, rp, []int{it.Number}, 0, back)
}

// approveMergeAsYou is Approve merge (#161): the person's GitHub approval
// of exactly sha goes on the PR through a fresh sign-in, then the merge is
// approved in chuck as them (mergeApproved). In a chuck-gated repo a PR
// that touches a path CODEOWNERS gives to a person needs that person's own
// review, which chuck/loop alone never gives. Anything but a held PR whose
// reviewed head is sha, in an enabled repo, is refused here, before
// anything is sent to GitHub.
func (p *Pages) approveMergeAsYou(w http.ResponseWriter, r *http.Request, rp memory.Repo, it memory.Item, sha, back string) {
	ok, err := p.mergeApprovable(r.Context(), rp, it, sha)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	if !ok || p.auth == nil {
		sess, _ := SessionFrom(r.Context())
		p.Log.Info("dashboard action refused", "action", loop.ActionApproveMerge, "repo", rp.Owner+"/"+rp.Name,
			"number", it.Number, "login", sess.Login, "state", it.State)
		note := movedOn(rp, it)
		if rp.Enabled && loop.State(it.State) == loop.StateAwaitingMerge {
			note = refusal{Why: "Nothing changed: the PR is no longer held on the head this page showed (a new push, or a new review).",
				Do: "Read the card again and approve the head it shows now."}
		}
		p.refuse(w, r, back, note)
		return
	}
	// The sign-in can take a while, and the PR can move on in it (a push,
	// a new review, a press from another tab): still asks again, before
	// the review.
	still := func(ctx context.Context) error {
		now, err := p.Store.ItemByNumber(ctx, rp.ID, memory.KindPR, it.Number)
		if err != nil {
			return err
		}
		ok, err := p.mergeApprovable(ctx, rp, now, sha)
		if err != nil {
			return err
		}
		if !ok || !now.StateSince.Equal(it.StateSince) {
			return errMovedOn
		}
		return nil
	}
	p.auth.beginApproveMerge(w, r, rp, it.Number, sha, still, back)
}

// mergeApprovable says whether PR it takes Approve merge of sha now: held
// for a person in an enabled repo, with sha the head its latest review
// saw. The transition checks the head against GitHub again.
func (p *Pages) mergeApprovable(ctx context.Context, rp memory.Repo, it memory.Item, sha string) (bool, error) {
	if !rp.Enabled || it.Kind != memory.KindPR || loop.State(it.State) != loop.StateAwaitingMerge || sha == "" {
		return false, nil
	}
	runs, err := p.Store.AllRunsForItem(ctx, it.ID)
	if err != nil {
		return false, err
	}
	return reviewedSHAOf(runs) == sha, nil
}

// mergeApproved applies Approve merge whose sign-in came back: the
// person's approval is on the PR, so the merge is approved in chuck as
// them. If GitHub refused the sign-in or the review, nothing is applied
// and the page says so.
func (p *Pages) mergeApproved(w http.ResponseWriter, r *http.Request, sess memory.Session, pa pendingApproval, done []int, err error) {
	unread := false
	for _, n := range done {
		in := loop.DashboardInput{Action: loop.ActionApproveMerge, SHA: pa.mergeSHA, Actor: sess.Login, ActorID: sess.UserID}
		res, aerr := p.Actions.Act(r.Context(), pa.repo.ID, memory.KindPR, n, in)
		switch {
		case aerr != nil:
			unread = true
			p.Log.Error("dashboard review posted but the merge not approved", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "err", aerr)
		case len(res.Changes) == 0 && len(res.Effects) == 0 && p.pastMerge(r, pa.repo, n):
			// The review is itself a human's approval, so its webhook
			// delivery can approve the merge before this does.
			p.Log.Info("dashboard action", "action", in.Action, "repo", pa.repo.Owner+"/"+pa.repo.Name, "number", n,
				"login", sess.Login, "as_person", true, "reason", "already approved by the review's delivery")
		case len(res.Changes) == 0 && len(res.Effects) == 0:
			unread = true
			p.Log.Warn("dashboard review posted but the merge not approved", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "reason", res.Reason)
		default:
			p.Log.Info("dashboard action", "action", in.Action, "repo", pa.repo.Owner+"/"+pa.repo.Name, "number", n,
				"login", sess.Login, "as_person", true, "reason", res.Reason)
		}
	}
	back := pa.back
	switch {
	case errors.Is(err, errMovedOn):
		p.Log.Info("dashboard merge approval not made: the PR moved on", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "login", sess.Login)
		back += "?answer=merge-moved"
	case unread:
		back += "?answer=merge-unread"
	case err != nil:
		p.Log.Warn("dashboard merge approval not made", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "login", sess.Login, "err", err.Error())
		back += "?answer=merge-failed"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// pastMerge says whether PR n has already left awaiting-merge for the
// merge or what follows it, as an approval of its head moves it.
func (p *Pages) pastMerge(r *http.Request, rp memory.Repo, n int) bool {
	it, err := p.Store.ItemByNumber(r.Context(), rp.ID, memory.KindPR, n)
	if err != nil {
		return false
	}
	switch loop.State(it.State) {
	case loop.StateMerging, loop.StateMerged, loop.StateValidating, loop.StateAwaitingProdApproval, loop.StatePromoting, loop.StateDone:
		return true
	}
	return false
}

// approveAll is Approve all on an approach (#113): one sign-in labels
// every issue of it still waiting for approval, as the person, in the
// order its intake listed them, and each is approved as it comes back.
// A parent that is not an approach, or one with nothing waiting, is
// refused here, before anything is sent to GitHub.
func (p *Pages) approveAll(w http.ResponseWriter, r *http.Request, rp memory.Repo, it memory.Item, back string) {
	var a approach
	ok := false
	if rp.Enabled && p.auth != nil {
		items, err := p.Store.Items(r.Context(), rp.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		b, err := p.briefer(r.Context(), rp.ID, items)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		// The list is worked out again from GitHub now, and must be the
		// one the confirm named: an issue that came back to waiting, or
		// one GitHub no longer lists, is never approved unseen.
		a, ok = b.approachOf(rp, it, p.openIssues(r, rp, items).live)
		ok = ok && len(a.Waiting) > 0 && a.List() == r.PostFormValue("numbers")
	}
	if !ok {
		sess, _ := SessionFrom(r.Context())
		p.Log.Info("dashboard action refused", "action", actionApproveAll, "repo", rp.Owner+"/"+rp.Name,
			"number", it.Number, "login", sess.Login, "state", it.State)
		note := movedOn(rp, it)
		if rp.Enabled {
			note = refusal{Why: "Nothing changed: the issues waiting under this approach are not the list the page showed (one was approved, came back, or left it on GitHub).",
				Do: "Check the list as it stands now and press Approve all again."}
		}
		p.refuse(w, r, back, note)
		return
	}
	// Only when this press leaves nothing of it waiting: a held issue is
	// still to be approved on its own.
	closeAfter := 0
	if a.closable() && len(a.Held) == 0 && a.More == 0 {
		closeAfter = it.Number
	}
	p.auth.beginApproval(w, r, rp, a.Numbers(), closeAfter, back)
}

// approved applies an approval whose sign-in came back. Each issue GitHub
// labeled as the person is approved as them; the label's own delivery
// would approve it too, and whichever comes second changes nothing. If
// GitHub refused the sign-in or a label, nothing past it is approved and
// the page says so.
func (p *Pages) approved(w http.ResponseWriter, r *http.Request, sess memory.Session, pa pendingApproval, labeled []int, err error) {
	if pa.mergeSHA != "" {
		p.mergeApproved(w, r, sess, pa, labeled, err)
		return
	}
	if pa.sendBack {
		p.sentBack(w, r, sess, pa, labeled, err)
		return
	}
	if pa.answer != "" {
		p.answered(w, r, sess, pa, labeled, err)
		return
	}
	for _, n := range labeled {
		in := loop.DashboardInput{Action: loop.ActionApprove, Actor: sess.Login, ActorID: sess.UserID}
		res, aerr := p.Actions.Act(r.Context(), pa.repo.ID, memory.KindIssue, n, in)
		if aerr != nil {
			// The label is on as the person; its delivery or the tick
			// applies the approval.
			p.Log.Error("dashboard approval failed after labeling", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "err", aerr)
			continue
		}
		p.Log.Info("dashboard action", "action", in.Action, "repo", pa.repo.Owner+"/"+pa.repo.Name, "number", n,
			"login", sess.Login, "as_person", true, "reason", res.Reason)
	}
	// An approach whose issues were all approved is closed: nothing in
	// it is built.
	if err == nil && pa.closeAfter != 0 {
		in := loop.DashboardInput{Action: loop.ActionCloseApproach, Actor: sess.Login, ActorID: sess.UserID}
		if _, aerr := p.Actions.Act(r.Context(), pa.repo.ID, memory.KindIssue, pa.closeAfter, in); aerr != nil {
			p.Log.Error("dashboard could not close the approach", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", pa.closeAfter, "login", sess.Login, "err", aerr)
		}
	}
	back := pa.back
	if err != nil {
		p.Log.Warn("dashboard approval not made", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "labeled", labeled, "login", sess.Login, "err", err.Error())
		back += "?approval=failed"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// maxAnswer bounds an answer to chuck, in characters.
const maxAnswer = 2000

// answer is Send my answer on a card (#134): the person's words go onto
// the issue as their own edit, through a fresh sign-in like Approve, and
// intake then reads the issue again. Only an issue waiting for approval
// (a plan's parent takes feedback on the plan, #169) that is not a part of
// a plan being written again, or one intake escalated with questions,
// takes one;
// anything else is refused before anything is sent to GitHub.
func (p *Pages) answer(w http.ResponseWriter, r *http.Request) {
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
	back := itemPath(rp, it.Number)
	if r.PostFormValue("back") == "home" {
		back = "/"
	}
	// The answer form (#163) names the questions it showed; the typed box
	// does not.
	asked := r.PostFormValue("asked")
	text := cleanAnswer(r.PostFormValue("answer"))
	if asked == "" && (text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxAnswer) {
		http.Error(w, fmt.Sprintf("an answer is 1 to %d characters", maxAnswer), http.StatusBadRequest)
		return
	}
	ok, requeue, why, err := p.answerable(r.Context(), rp, it)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	ok = ok && p.auth != nil
	if !ok {
		sess, _ := SessionFrom(r.Context())
		p.Log.Info("dashboard action refused", "action", "answer", "repo", rp.Owner+"/"+rp.Name,
			"number", it.Number, "login", sess.Login, "state", it.State)
		note := movedOn(rp, it)
		if rp.Enabled {
			if why == "" {
				why = "#" + strconv.Itoa(it.Number) + " is " + it.State + " now and is not waiting for an answer"
			}
			note = refusal{Why: "Nothing changed: " + why + ", so your answer was not sent and chuck did not keep it.",
				Do: "Your browser's Back button may still have the text."}
		}
		p.refuse(w, r, back, note)
		return
	}
	if asked != "" {
		asks, now, err := p.itemAsks(r.Context(), rp, it)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		if now == "" || now != asked {
			sess, _ := SessionFrom(r.Context())
			p.Log.Info("dashboard answer not made: chuck's questions changed", "repo", rp.Owner+"/"+rp.Name,
				"number", it.Number, "login", sess.Login)
			http.Redirect(w, r, back+"?answer=changed", http.StatusSeeOther)
			return
		}
		if text, err = composeAnswer(asks, r.PostForm); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	// The sign-in can take a while, and the item can move on in it (an
	// Approve from another tab): still asks again, before the edit.
	still := func(ctx context.Context) error {
		now, err := p.Store.ItemByNumber(ctx, rp.ID, memory.KindIssue, it.Number)
		if err != nil {
			return err
		}
		ok2, requeue2, _, err := p.answerable(ctx, rp, now)
		if err != nil {
			return err
		}
		if !ok2 || requeue2 != requeue {
			return errMovedOn
		}
		if asked != "" {
			if _, fp, err := p.itemAsks(ctx, rp, now); err != nil {
				return err
			} else if fp != asked {
				return errMovedOn
			}
		}
		return nil
	}
	p.auth.beginAnswer(w, r, rp, it.Number, text, requeue, still, back)
}

// sendBack is Send back with feedback on a merge card (#154): the
// person's words go onto the held PR as their own comment, through a fresh
// sign-in like Approve, and the PR then goes back to its builder. Only a
// PR held for a person with a builder takes it; anything else is refused
// before anything is sent to GitHub.
func (p *Pages) sendBack(w http.ResponseWriter, r *http.Request) {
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
	back := itemPath(rp, it.Number)
	if r.PostFormValue("back") == "home" {
		back = "/"
	}
	text := strings.TrimSpace(strings.ReplaceAll(r.PostFormValue("feedback"), "\r\n", "\n"))
	if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxAnswer {
		http.Error(w, fmt.Sprintf("feedback is 1 to %d characters", maxAnswer), http.StatusBadRequest)
		return
	}
	if !sendBackable(rp, it) || p.auth == nil {
		sess, _ := SessionFrom(r.Context())
		p.Log.Info("dashboard action refused", "action", "send_back", "repo", rp.Owner+"/"+rp.Name,
			"number", it.Number, "login", sess.Login, "state", it.State)
		note := movedOn(rp, it)
		if rp.Enabled {
			state := it.State
			if it.Builder == "" {
				state += " with no builder"
			}
			note = refusal{Why: "Nothing changed: only a PR held for you that has a builder can be sent back, and #" + strconv.Itoa(it.Number) + " is " + state + ".",
				Do: "Comment on the PR on GitHub instead, or close it out."}
		}
		p.refuse(w, r, back, note)
		return
	}
	// The sign-in can take a while, and the PR can move on in it (a push,
	// an approval from another tab): still asks again, before the comment.
	still := func(ctx context.Context) error {
		now, err := p.Store.ItemByNumber(ctx, rp.ID, memory.KindPR, it.Number)
		if err != nil {
			return err
		}
		if !sendBackable(rp, now) || !now.StateSince.Equal(it.StateSince) {
			return errMovedOn
		}
		return nil
	}
	p.auth.beginSendBack(w, r, rp, it.Number, text, still, back)
}

// sendBackable says whether PR it takes feedback now: held for a person
// in an enabled repo, with a builder to send it back to.
func sendBackable(rp memory.Repo, it memory.Item) bool {
	return rp.Enabled && it.Kind == memory.KindPR && loop.State(it.State) == loop.StateAwaitingMerge && it.Builder != ""
}

// sentBack applies feedback whose sign-in came back: the feedback is on
// the PR as the person, so the PR goes back to its builder, as them. If
// GitHub refused the sign-in or the comment, nothing is applied and the
// page says so.
func (p *Pages) sentBack(w http.ResponseWriter, r *http.Request, sess memory.Session, pa pendingApproval, done []int, err error) {
	unread := false
	for _, n := range done {
		in := loop.DashboardInput{Action: loop.ActionSendBack, Actor: sess.Login, ActorID: sess.UserID}
		res, aerr := p.Actions.Act(r.Context(), pa.repo.ID, memory.KindPR, n, in)
		switch {
		case aerr != nil:
			unread = true
			p.Log.Error("dashboard feedback posted but the PR not sent back", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "err", aerr)
		case len(res.Changes) == 0:
			unread = true
			p.Log.Warn("dashboard feedback posted but the PR not sent back", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "reason", res.Reason)
		default:
			p.Log.Info("dashboard action", "action", in.Action, "repo", pa.repo.Owner+"/"+pa.repo.Name, "number", n,
				"login", sess.Login, "as_person", true, "reason", res.Reason)
		}
	}
	back := pa.back
	switch {
	case errors.Is(err, errMovedOn):
		p.Log.Info("dashboard feedback not posted: the PR moved on", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "login", sess.Login)
		back += "?answer=feedback-moved"
	case unread:
		back += "?answer=feedback-unread"
	case err != nil:
		p.Log.Warn("dashboard feedback not posted", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "login", sess.Login, "err", err.Error())
		back += "?answer=feedback-failed"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// answerNotice is the fixed notice for how an answer or feedback ended,
// from the answer query value the redirect set; anything else is no
// notice.
func answerNotice(v string) string {
	switch v {
	case "merge-failed":
		return "GitHub did not take your approval, so nothing was approved. Press again; if it keeps failing, approve the PR on GitHub, or for a PR you opened yourself, which GitHub never lets you approve, add the loop:approve-merge label there."
	case "merge-moved":
		return "The PR moved on while you signed in, so nothing was approved. Look at its card again."
	case "merge-unread":
		return "Your approval is on the PR on GitHub, but chuck did not approve the merge. Open the PR in chuck to see where it is."
	case "feedback-failed":
		return "GitHub did not take your feedback, so the PR is as it was. Send it again; if it keeps failing, comment on the PR on GitHub."
	case "feedback-moved":
		return "The PR moved on while you signed in, so your feedback was not posted. Nothing changed."
	case "feedback-unread":
		return "Your feedback is on the PR, but chuck did not send it back to the builder. Open the PR in chuck to see where it is."
	case "changed":
		return "chuck's questions changed while you answered, so nothing was sent. Here they are as they stand now."
	case "failed":
		return "GitHub did not take your answer, so the issue is as it was. Send it again; if it keeps failing, add it to the issue on GitHub."
	case "moved":
		return "The issue moved on while you signed in, so your answer was not added. Nothing changed."
	case "unread":
		return "Your answer is on the issue, but chuck did not send it back to intake. Open the issue in chuck to see where it is."
	}
	return ""
}

// answerable says whether issue it takes an answer now, and whether it
// goes back to intake by Re-queue (intake's questions) rather than
// Reintake (criteria waiting for approval). A plan's parent takes
// feedback on the whole plan (#169) while none of its parts is past
// approval; a part of a plan intake is writing again takes nothing until
// it is written.
//
// why, when it is not answerable but waits for approval, says why in a
// clause for the refusal notice; otherwise it is empty.
func (p *Pages) answerable(ctx context.Context, rp memory.Repo, it memory.Item) (ok, requeue bool, why string, err error) {
	if !rp.Enabled || it.Kind != memory.KindIssue {
		return false, false, "", nil
	}
	switch loop.State(it.State) {
	case loop.StateAwaitingApproval:
		items, err := p.Store.Items(ctx, rp.ID)
		if err != nil {
			return false, false, "", err
		}
		b, err := p.briefer(ctx, rp.ID, items)
		if err != nil {
			return false, false, "", err
		}
		switch {
		case b.rereadOf(it) != 0:
			return false, false, "intake is writing the plan this is part of again, so it takes answers once intake reports", nil
		case len(b.children(it)) > 0 && !b.planOpen(it):
			return false, false, "a part of this plan is already past approval, so the plan takes no more feedback", nil
		}
		return true, false, "", nil
	case loop.StateNeedsHuman:
		return it.EscalatedFrom == string(loop.StateIntake), true, "", nil
	}
	return false, false, "", nil
}

// answered applies an answer whose sign-in came back: the answer is on
// the issue as the person, so intake reads it again, as them. If GitHub
// refused the sign-in or the edit, nothing is applied and the page says so.
func (p *Pages) answered(w http.ResponseWriter, r *http.Request, sess memory.Session, pa pendingApproval, done []int, err error) {
	action, unread := loop.ActionReintake, false
	if pa.requeue {
		action = loop.ActionRequeue
	}
	for _, n := range done {
		// Record what chuck wrote as the person, so intake can tell it
		// from an answer heading anyone could add to the body. Without
		// the record intake would not follow it, so it is not sent back.
		it, rerr := p.Store.ItemByNumber(r.Context(), pa.repo.ID, memory.KindIssue, n)
		if rerr == nil {
			rerr = p.Store.InsertAnswer(r.Context(), memory.Answer{ItemID: it.ID, UserID: sess.UserID, Login: sess.Login, Body: pa.answer}, p.now())
		}
		if rerr != nil {
			unread = true
			p.Log.Error("dashboard answer added on GitHub but not recorded", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "err", rerr)
			continue
		}
		in := loop.DashboardInput{Action: action, Actor: sess.Login, ActorID: sess.UserID}
		res, aerr := p.Actions.Act(r.Context(), pa.repo.ID, memory.KindIssue, n, in)
		if aerr != nil {
			unread = true
			p.Log.Error("dashboard answer applied on GitHub but intake not restarted", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "err", aerr)
			continue
		}
		if len(res.Changes) == 0 {
			// The answer is on the issue, but the table would not send
			// it back to intake: say so rather than look done.
			p.Log.Warn("dashboard answer added but intake not restarted", "repo", pa.repo.Owner+"/"+pa.repo.Name,
				"number", n, "login", sess.Login, "reason", res.Reason)
			unread = true
			continue
		}
		p.Log.Info("dashboard action", "action", in.Action, "repo", pa.repo.Owner+"/"+pa.repo.Name, "number", n,
			"login", sess.Login, "as_person", true, "answered", true, "reason", res.Reason)
	}
	back := pa.back
	switch {
	case errors.Is(err, errMovedOn):
		p.Log.Info("dashboard answer not made: the item moved on", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "login", sess.Login)
		back += "?answer=moved"
	case unread:
		back += "?answer=unread"
	case err != nil:
		p.Log.Warn("dashboard answer not made", "repo", pa.repo.Owner+"/"+pa.repo.Name,
			"numbers", pa.numbers, "login", sess.Login, "err", err.Error())
		back += "?answer=failed"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// cancel is Cancel on a run page or in the running list on /repos. The
// run is named in the path; Transition refuses it if it is no longer the
// item's open run.
func (p *Pages) cancel(w http.ResponseWriter, r *http.Request) {
	rp, it, run, err := p.runFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	back := fmt.Sprintf("/r/%s/%s/runs/%d", url.PathEscape(rp.Owner), url.PathEscape(rp.Name), run.ID)
	switch r.PostFormValue("back") {
	case "home":
		back = "/"
	case "repos":
		back = "/repos"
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
		p.refuse(w, r, itemPath(rp, n), refusal{Why: "Nothing changed: #" + strconv.Itoa(n) + " is a PR in the loop, and intake starts only on an issue.",
			Do: "Give the number of the issue the PR is for."})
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
	note := readOnly(rp)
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
		if refused {
			note = p.explainPress(r, rp, kind, number, res.Reason)
		}
	} else {
		p.Log.Info("dashboard action refused: repo is read-only", "action", in.Action,
			"repo", rp.Owner+"/"+rp.Name, "login", sess.Login)
	}
	if refused {
		p.refuse(w, r, back, note)
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// explainPress is explain for a press the loop refused. The repo's items
// are read only to name what holds the slots at a WIP limit, and a failed
// read leaves them unnamed rather than failing the page.
func (p *Pages) explainPress(r *http.Request, rp memory.Repo, kind string, number int, reason string) refusal {
	var items []memory.Item
	var it *memory.Item
	if reWIP.MatchString(reason) {
		all, err := p.Store.Items(r.Context(), rp.ID)
		if err != nil {
			p.Log.Warn("refused press: items not read", "repo", rp.Owner+"/"+rp.Name, "err", err)
		}
		items = all
		for i := range all {
			if all[i].Kind == kind && all[i].Number == number {
				it = &all[i]
			}
		}
	}
	return explain(reason, rp, it, items)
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
