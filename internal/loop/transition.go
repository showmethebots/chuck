package loop

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
)

// Labels a human adds to drive the loop. chuck's own state labels mirror
// the state; a label event counts only when a human sent it.
const (
	LabelIntake       = "loop:intake"
	LabelReady        = "loop:ready"
	LabelApproveMerge = "loop:approve-merge"
	LabelApproveProd  = "loop:approve-prod"
)

// Transition decides what an input does to an item: the state changes, for
// this item and any other it moves (the linked issue or PR, sub-issues,
// the next ready item a freed WIP slot starts), and the effects the
// executor then runs. It reads nothing and calls nothing; everything it
// needs from GitHub or the store arrives in in.Facts.
//
// item is nil when the input names something not yet in the loop.
func Transition(item *Item, repo Repo, cfg *config.Loop, in Input, now time.Time) Result {
	t := &txn{repo: repo, cfg: cfg, in: in, f: in.Facts, now: now, active: in.Facts.ActiveCount}
	if item != nil {
		t.item = *item
	}
	switch in.Kind {
	case InputWebhook:
		if in.Webhook == nil {
			return noop("webhook input without a webhook")
		}
		t.webhook(item, *in.Webhook)
	case InputVerdict:
		if in.Verdict == nil || item == nil {
			return noop("verdict without a run or item")
		}
		t.verdict(*in.Verdict)
	case InputDashboard:
		if in.Action == nil {
			return noop("dashboard input without an action")
		}
		t.dashboard(item, *in.Action)
	case InputTick:
		if item == nil {
			return noop("tick without an item")
		}
		t.tick()
	default:
		return noop("unknown input kind " + string(in.Kind))
	}
	if len(t.res.Changes) > 0 || in.Kind == InputTick {
		t.startNext()
	}
	// Set last: startNext replaces an approved item's change when a slot
	// takes it at once.
	if t.approved != nil {
		for i := range t.res.Changes {
			if t.res.Changes[i].Item.Key() == *t.approved {
				t.res.Changes[i].Criteria = t.f.ApprovalBody
			}
		}
	}
	return t.res
}

func noop(reason string) Result { return Result{Reason: reason} }

type txn struct {
	item   Item
	repo   Repo
	cfg    *config.Loop
	in     Input
	f      Facts
	now    time.Time
	active int
	res    Result
	load   map[string]int // active items per builder, counting this result's assignments
	// merged is set once the PR in merging is known to have merged, so a move
	// out of merging to done (a merge-only repo) keeps its approval.
	merged bool
	// approved is the issue this input approved, if any.
	approved *Key
}

func (t *txn) skip(format string, a ...any) {
	t.res.Reason = fmt.Sprintf(format, a...)
}

func (t *txn) effect(e Effect) { t.res.Effects = append(t.res.Effects, e) }

// move records a change and its standard effects: the state label, a
// mention at a human gate, and, when launch is set and the new state runs a
// stage, a launch (or a pending stage under auto_advance: false).
func (t *txn) move(it Item, to State, reason string, launch bool) {
	c := Change{Item: it, To: to, Reason: reason}
	if to == StateNeedsHuman {
		c.EscalatedFrom = it.State
		if it.State == StateNeedsHuman || it.State == "" || (it.State == StateAwaitingMerge && it.EscalatedFrom == StateMerging) {
			c.EscalatedFrom = it.EscalatedFrom
		}
	}
	if it.State.HoldsSlot() {
		t.active--
	}
	if to.HoldsSlot() {
		t.active++
	}
	key := it.Key()
	// Approval lives on a commit, not the PR. Revoke it even on a
	// close or an engine escalation, before any cosmetic effects.
	if it.State == StateMerging && to != StateMerged && to != StateMerging && (!t.merged || to != StateDone) {
		t.effect(Effect{Kind: EffectWithdrawApproval, Item: key, Status: StatusFailure, Text: "approval withdrawn"})
	}
	label := Effect{Kind: EffectStateLabel, Item: key, State: to}
	if to == StateReview && t.f.PR != nil {
		// Every handoff has a label effect, even a manually stepped
		// review with no launch yet. Record the accepted revision there.
		label.SHA, label.BaseRef = t.f.PR.HeadSHA, t.f.PR.BaseRef
	}
	t.effect(label)
	if launch {
		if stage, ok := stageFor(to); ok {
			if t.cfg.AutoAdvance {
				t.effect(Effect{Kind: EffectLaunch, Item: key, Stage: stage, SHA: label.SHA, BaseRef: label.BaseRef})
			} else {
				c.PendingStage = stage
			}
		}
	}
	switch to {
	case StateNeedsHuman, StateAwaitingApproval, StateAwaitingMerge, StateAwaitingProdApproval:
		t.effect(Effect{Kind: EffectMention, Item: key, State: to, Text: reason})
	}
	t.res.Changes = append(t.res.Changes, c)
	if t.res.Reason == "" {
		t.res.Reason = reason
	}
}

func (t *txn) changed(k Key) bool {
	for _, c := range t.res.Changes {
		if c.Item.Key() == k {
			return true
		}
	}
	return false
}

// startNext fills free WIP slots with the oldest ready items, including any
// this result just made ready, which are newer than every queued one. One
// that waits for another issue is passed over for the next (#176).
func (t *txn) startNext() {
	queue := []Item{}
	for _, r := range t.f.Ready {
		if r.State == StateReady && !t.changed(r.Key()) {
			queue = append(queue, r)
		}
	}
	if t.in.Kind == InputTick && t.item.State == StateReady && !t.changed(t.item.Key()) &&
		!slices.ContainsFunc(queue, func(r Item) bool { return r.Key() == t.item.Key() }) {
		queue = append(queue, t.item)
	}
	for _, c := range t.res.Changes {
		if c.To == StateReady {
			// The item as it was before this result: its change to ready
			// is replaced below, and a Change carries the state the store
			// still has.
			queue = append(queue, c.Item)
		}
	}
	held := "" // why the item this input is for stays ready
	for _, r := range queue {
		if len(t.cfg.Builders) == 0 {
			// unstaffed is not active, so it needs no WIP slot.
			t.dropChange(r.Key())
			t.move(r, StateUnstaffed, "the repo's loop.json names no builder", false)
			continue
		}
		if t.active >= t.cfg.WIPLimit {
			break
		}
		if why := t.doctorHold(); why != "" {
			// Everything ready waits as it is; the next tick asks again.
			if r.Key() == t.item.Key() {
				held = why
			}
			break
		}
		if why := t.dependsHold(r); why != "" {
			if r.Key() == t.item.Key() {
				held = why
			}
			continue
		}
		// An item already moved this round moves once; replace its change.
		t.dropChange(r.Key())
		t.assign(r)
	}
	if held != "" && len(t.res.Changes) == 0 {
		t.res.Reason = held
	}
}

// dependsHold says what a ready item waits for, or "" when GitHub says
// every issue it depends on is closed (#176). It names the first that is
// not: chuck reads no further.
func (t *txn) dependsHold(r Item) string {
	body := r.ApprovedBody
	if t.approved != nil && *t.approved == r.Key() && t.f.ApprovalBody != nil {
		body = *t.f.ApprovalBody // what this input approved
	}
	d := DependsOn(t.repo.FullName, r.Number, body)
	if d.Unread != "" {
		return "not assigned: " + d.Unread
	}
	own := 0
	for _, n := range d.Issues {
		if slices.Contains(t.f.OwnPlans, OwnPlan{Issue: r.Number, Plan: n}) {
			own++
		} else if !slices.Contains(t.f.DependsClosed, n) {
			return fmt.Sprintf("not assigned: waits for #%d", n)
		}
	}
	if own > 0 && own == len(d.Issues) {
		return "not assigned: " + OnlyOwnPlan
	}
	return ""
}

// doctorHold says why the repo may not be given work now, or "" when
// doctor ran and no check missed (#168).
func (t *txn) doctorHold() string {
	switch d := t.f.Doctor; {
	case d == nil:
		return "not assigned: doctor has not checked the repo"
	case len(d.Misses) > 0:
		return "not assigned: doctor misses " + strings.Join(d.Misses, ", ")
	}
	return ""
}

// assign gives a ready item a builder: of the builders whose permissions
// chuck has seen and passed, the one with the fewest active items in the
// repo, ties going to the first in loop.json. chuck launches nothing; the
// builder's handoff is the next input. A builder whose permissions chuck
// has not seen, or that holds one it may not, is never assigned; when no
// listed builder passes, the item escalates with each one's reason.
func (t *txn) assign(r Item) {
	if t.load == nil {
		t.load = map[string]int{}
		for k, v := range t.f.BuilderActive {
			t.load[k] = v
		}
	}
	name := ""
	var reasons []string
	for _, b := range t.cfg.Builders {
		refusal, checked := t.f.BuilderPermissions[b]
		switch {
		case !checked:
			reasons = append(reasons, fmt.Sprintf("builder %s not assigned: chuck has not read its App's permissions", b))
		case refusal != "":
			reasons = append(reasons, fmt.Sprintf("builder %s not assigned: %s", b, refusal))
		case name == "" || t.load[b] < t.load[name]:
			name = b
		}
	}
	if name == "" {
		t.move(r, StateNeedsHuman, strings.Join(reasons, "; "), false)
		t.escalatedFromReady()
		return
	}
	t.move(r, StateBuilding, "assigned builder "+name, false)
	t.res.Changes[len(t.res.Changes)-1].Builder = name
	t.effect(Effect{Kind: EffectBuilderLabel, Item: r.Key(), Text: name})
	t.load[name]++
}

func (t *txn) dropChange(k Key) {
	for i, c := range t.res.Changes {
		if c.Item.Key() == k {
			// The dropped change's effects stay: its label is overwritten by
			// the next, and a ready item has no launch or mention to undo.
			t.res.Changes = append(t.res.Changes[:i], t.res.Changes[i+1:]...)
			return
		}
	}
}

// --- webhooks ---

func (t *txn) webhook(item *Item, w WebhookInput) {
	human := t.repo.isHuman(w.SenderID)
	switch {
	case w.Event == "issues" && w.Action == "labeled" && w.Label == LabelIntake:
		if !human {
			t.skip("%s added by a non-human", w.Label)
			return
		}
		t.startIntake(item, w.Number, 0)
	case (w.Event == "issues" && w.Action == "labeled" && w.Label == LabelReady):
		if !human {
			t.skip("%s added by a non-human", w.Label)
			return
		}
		t.approve(item)
	case w.Event == "issues" && w.Action == "unlabeled" && w.Label == LabelReady:
		// chuck's own label sync removes loop:ready as the item moves on;
		// only a person taking it off withdraws an approval.
		if !human {
			t.skip("%s removed by a non-human", w.Label)
			return
		}
		t.unapprove(item, w.Label+" removed")
	case w.Event == "issues" && w.Action == "closed":
		// An issue closed before it is approved leaves the loop, so a part
		// a rewritten plan drops never asks for approval (#169). Closing
		// builds nothing, so whoever closed it, it fails closed.
		if !t.is(item, KindIssue, StateAwaitingApproval) {
			return
		}
		t.move(*item, StateClosed, "closed on GitHub before it was approved", false)
	case w.Event == "issues" && w.Action == "reopened":
		// A person reopening an issue the loop closed starts it over at
		// intake, as loop:intake would on a new one; it waits for a yes
		// again before anything is built.
		if !human {
			t.skip("reopened by a non-human")
			return
		}
		if !t.is(item, KindIssue, StateClosed) {
			return
		}
		t.move(*item, StateIntake, "reopened on GitHub; intake reads it again", true)
	case w.Event == "pull_request" && w.Action == "labeled" && w.Label == LabelApproveProd:
		if !human {
			t.skip("%s added by a non-human", w.Label)
			return
		}
		t.promote(item)
	case w.Event == "pull_request" && w.Action == "labeled" && w.Label == LabelApproveMerge:
		if !human {
			t.skip("%s added by a non-human", w.Label)
			return
		}
		t.approveMerge(item, w.SHA)
	case w.Event == "pull_request_review" && w.Action == "submitted":
		if w.ReviewState != "approved" {
			t.skip("review %s is not an approval", w.ReviewState)
			return
		}
		if !human {
			t.skip("approval by a non-human")
			return
		}
		t.approveMerge(item, w.SHA)
	case w.Event == "pull_request" && (w.Action == "ready_for_review" || w.Action == "opened"):
		t.handoff(item, w)
	case w.Event == "pull_request" && (w.Action == "synchronize" || w.Action == "edited" && w.BaseChanged):
		t.invalidateReview(item, w, human)
	case w.Event == "pull_request" && w.Action == "closed":
		t.prClosed(item, w)
	case w.Event == "workflow_run" && w.Action == "completed":
		t.workflowRun(item, w)
	default:
		t.skip("no rule for %s.%s", w.Event, w.Action)
	}
}

func (t *txn) startIntake(item *Item, number, ratchetOf int) {
	if item != nil {
		t.skip("#%d is already in the loop (%s)", number, item.State)
		return
	}
	if number <= 0 {
		t.skip("no issue number")
		return
	}
	t.move(Item{Kind: KindIssue, Number: number, RatchetOf: ratchetOf}, StateIntake, "intake started", true)
}

func (t *txn) approve(item *Item) {
	if !t.is(item, KindIssue, StateAwaitingApproval) {
		return
	}
	// A parent split into sub-issues with no criteria of its own is an
	// approach, not work (#113): approving it closes it out of the loop,
	// and only its sub-issues, each approved on its own, are built.
	if b := t.f.ApprovalBody; b != nil && len(t.f.SubIssues) > 0 && len(IssueCriteria(*b)) == 0 {
		t.move(*item, StateClosed, "approach approved; its sub-issues carry the work, each approved on its own", false)
		return
	}
	t.move(*item, StateReady, "approved", false)
	key := item.Key()
	t.approved = &key
}

// closeApproach closes a parent that GitHub, as read now, shows is only an
// approach: sub-issues and no AC-n criteria of its own (#113). Anything
// else is refused, never approved: this press carries no person's label.
func (t *txn) closeApproach(item *Item, actor string) {
	if !t.is(item, KindIssue, StateAwaitingApproval) {
		return
	}
	switch b := t.f.ApprovalBody; {
	case b == nil:
		t.skip("#%d's body was not read", item.Number)
	case len(t.f.SubIssues) == 0:
		t.skip("#%d has no sub-issues on GitHub; it is not an approach", item.Number)
	case len(IssueCriteria(*b)) > 0:
		t.skip("#%d has AC-n criteria of its own; approve it as work", item.Number)
	default:
		t.move(*item, StateClosed, "approach closed by "+actor+"; its sub-issues carry the work", false)
	}
}

// unapprove takes back an approval no builder has picked up yet (#104):
// the item waits for approval again. Once assigned, the builder has the
// work: release takes it back, or its PR is closed.
func (t *txn) unapprove(item *Item, reason string) {
	switch {
	case item == nil:
		t.skip("not in the loop")
	case item.Kind != KindIssue:
		t.skip("not a loop issue")
	case item.State != StateReady && item.State != StateUnstaffed:
		t.skip("item is %s; only a ready or unstaffed item can be unapproved", item.State)
	default:
		t.move(*item, StateAwaitingApproval, reason, false)
	}
}

func (t *txn) promote(item *Item) {
	if !t.is(item, KindPR, StateAwaitingProdApproval) {
		return
	}
	t.move(*item, StatePromoting, "promotion approved", false)
	t.dispatchProd()
}

// approveMerge is a human's approval of the reviewed head of a PR that a
// clean review left pending (see holds): chuck/loop turns green on that
// head and chuck merges it. Failure blocks approval: sweep findings from
// before #73 need a new review; withdrawal needs a re-queue to pending.
func (t *txn) approveMerge(item *Item, sha string) {
	if !t.is(item, KindPR, StateAwaitingMerge) {
		return
	}
	pr := t.f.PR
	switch {
	case pr == nil || !pr.Open:
		t.skip("PR is not open")
	case pr.Draft:
		t.returnForHandoff(*item, "PR is a draft; mark ready before approval")
	case sha == "" || sha != pr.HeadSHA:
		t.skip("approval is for %s, not the head %s", short(sha), short(pr.HeadSHA))
	case sha != t.f.ReviewedSHA:
		t.skip("approval is for %s, which was not reviewed", short(sha))
	case pr.LoopStatus != StatusPending:
		t.skip("PR is not waiting for approval (chuck/loop is %q)", pr.LoopStatus)
	case t.baseProblem(pr, t.f.ReviewedBase) != "":
		// A retarget whose edited delivery was missed: never merge
		// anywhere but the default branch, and never a diff the review
		// did not see.
		t.returnForHandoff(*item, "approved, but "+t.baseProblem(pr, t.f.ReviewedBase))
	default:
		t.move(*item, StateMerging, "merge approved for "+short(sha), false)
		t.approveOrWait(*item, pr, "approved by a human")
	}
}

// handoff is a builder's PR made ready for review: a ready_for_review
// event, or opened when it was never a draft. It counts only when every
// check in the spec's "Trust, by author only" holds, decided by ids,
// branch names and chuck's own record, never by what the PR says. The
// Closes line only names the issue the PR claims.
//
// A PR already in the loop is handed off again only from
// changes-requested (laterRound).
func (t *txn) handoff(item *Item, w WebhookInput) {
	if item != nil {
		t.laterRound(item, w)
		return
	}
	if w.Action == "opened" && w.Draft {
		t.skip("opened as a draft; ready for review is the handoff")
		return
	}
	b, ok := t.repo.builderFor(w.SenderID, headRef(t.f.PR))
	if !ok {
		t.skip("not sent by a builder")
		return
	}
	switch n := len(t.f.Claims); {
	case n == 0 && b.SelfStart && t.f.SelfStartIssue > 0:
		t.selfStart(b, w)
		return
	case n == 0:
		t.skip("the PR closes no issue in the loop")
		return
	case n > 1:
		t.skip("the PR closes more than one issue in the loop: %v", t.f.Claims)
		return
	}
	is, pr := t.f.Linked, t.f.PR
	if is == nil || is.Kind != KindIssue || pr == nil || pr.Number != w.Number {
		t.skip("the claimed issue or the PR could not be read")
		return
	}
	if is.State == StateInPR {
		t.skip("#%d already has a PR in the loop", is.Number)
		return
	}
	var why []string
	if is.State != StateBuilding {
		why = append(why, fmt.Sprintf("#%d is %s, not building", is.Number, is.State))
	}
	if is.Builder != b.Name {
		why = append(why, fmt.Sprintf("#%d is not assigned to %s", is.Number, b.Name))
	}
	why = append(why, t.prChecks(w, b, pr, is.Number)...)
	if len(why) > 0 {
		t.skip("not a handoff: %s", strings.Join(why, "; "))
		return
	}
	t.move(*is, StateInPR, fmt.Sprintf("PR #%d handed off by %s", pr.Number, b.Name), false)
	t.move(Item{Kind: KindPR, Number: pr.Number, IssueNumber: is.Number}, StateReview,
		"ready for review from "+b.Name, true)
	t.res.Changes[len(t.res.Changes)-1].Builder = b.Name
}

// selfStart is the handoff of a builder with self_start: its PR closes
// one open issue that has no loop item, so the issue and the PR enter the
// loop together, in-pr and review. It skips awaiting-approval, so every
// other check of a handoff holds, and the PR takes a review slot like any
// other (WIP applies).
func (t *txn) selfStart(b config.Builder, w WebhookInput) {
	pr, n := t.f.PR, t.f.SelfStartIssue
	// Assignment gives an ordinary builder both of these; here nothing assigns,
	// so the repo must name the builder, and its App must have passed the
	// permission check, before it may skip the approval gate.
	if !slices.Contains(t.cfg.Builders, b.Name) {
		t.skip("not a handoff: %s is not a builder of this repo", b.Name)
		return
	}
	switch refusal, checked := t.f.BuilderPermissions[b.Name]; {
	case !checked:
		t.skip("not a handoff: chuck has not read %s's App permissions", b.Name)
		return
	case refusal != "":
		t.skip("not a handoff: builder %s is refused: %s", b.Name, refusal)
		return
	}
	if pr == nil || pr.Number != w.Number {
		t.skip("the PR could not be read")
		return
	}
	if why := t.prChecks(w, b, pr, n); len(why) > 0 {
		t.skip("not a handoff: %s", strings.Join(why, "; "))
		return
	}
	// After the merge, validate checks every AC-n of the issue, and an issue
	// with none can never pass it. Only a merge-only repo has no validate.
	if !t.cfg.MergeOnly() && len(t.f.IssueCriteria) == 0 {
		t.skip("not a handoff: this repo validates after the merge, and #%d has no AC-n criteria for it to check", n)
		return
	}
	if t.active >= t.cfg.WIPLimit {
		t.skip("WIP limit %d reached; mark the PR ready again when a slot frees", t.cfg.WIPLimit)
		return
	}
	t.move(Item{Kind: KindIssue, Number: n}, StateInPR, fmt.Sprintf("PR #%d self-started by %s", pr.Number, b.Name), false)
	t.res.Changes[len(t.res.Changes)-1].Builder = b.Name
	t.move(Item{Kind: KindPR, Number: pr.Number, IssueNumber: n}, StateReview,
		"ready for review from "+b.Name, true)
	t.res.Changes[len(t.res.Changes)-1].Builder = b.Name
}

// headRef is the PR's head branch as GitHub returned it, or "" when it
// could not be read.
func headRef(pr *PRFacts) string {
	if pr == nil {
		return ""
	}
	return pr.HeadRef
}

// prChecks are the handoff checks on the PR itself, the same for the
// first handoff and every later round: what is wrong, or nothing.
func (t *txn) prChecks(w WebhookInput, b config.Builder, pr *PRFacts, issue int) []string {
	var why []string
	if w.SHA == "" || w.SHA != pr.HeadSHA || w.BaseRef == "" || w.BaseRef != pr.BaseRef {
		why = append(why, "handoff does not match the current head and base")
	}
	if !pr.Open || pr.Draft {
		why = append(why, "the PR is not open and ready")
	}
	if pr.AuthorID != b.BotID {
		why = append(why, "the PR's author is not "+b.Name)
	}
	if !pr.SameRepo {
		why = append(why, "the PR's head is in a fork")
	}
	if b.BranchPrefix == "" || !strings.HasPrefix(pr.HeadRef, b.BranchPrefix) || pr.HeadRef == b.BranchPrefix {
		why = append(why, fmt.Sprintf("the PR's branch %q is not under %q", truncate(pr.HeadRef, 100), b.BranchPrefix))
	}
	if t.cfg.DefaultBranch == "" || pr.BaseRef != t.cfg.DefaultBranch {
		why = append(why, fmt.Sprintf("the PR's base %q is not %q", truncate(pr.BaseRef, 100), t.cfg.DefaultBranch))
	}
	if !pr.ClosesIssue {
		why = append(why, fmt.Sprintf("the PR does not close #%d", issue))
	}
	return why
}

// laterRound is a builder marking its PR ready again after a review
// found something: the same checks as the first handoff, against the PR
// item's own record, then the next review, unless review_rounds reviews
// have already run.
func (t *txn) laterRound(item *Item, w WebhookInput) {
	if item.Kind != KindPR || item.State != StateChangesRequested || w.Action != "ready_for_review" {
		t.skip("PR is already in the loop (%s)", item.State)
		return
	}
	b, ok := t.repo.builderFor(w.SenderID, headRef(t.f.PR))
	if !ok {
		t.skip("not sent by a builder")
		return
	}
	pr := t.f.PR
	if pr == nil || pr.Number != item.Number {
		t.skip("the PR could not be read")
		return
	}
	var why []string
	if item.Builder == "" || item.Builder != b.Name {
		why = append(why, fmt.Sprintf("PR #%d is not assigned to %s", item.Number, b.Name))
	}
	why = append(why, t.prChecks(w, b, pr, item.IssueNumber)...)
	if len(why) > 0 {
		t.skip("not a handoff: %s", strings.Join(why, "; "))
		return
	}
	if rounds := t.f.Attempts[config.StageReview]; rounds >= t.cfg.Limits.ReviewRounds {
		t.move(*item, StateNeedsHuman, fmt.Sprintf("ready again from %s, but %d of %d review rounds are used",
			b.Name, rounds, t.cfg.Limits.ReviewRounds), false)
		return
	}
	t.move(*item, StateReview, "ready again from "+b.Name, true)
}

// changesRequested sends a builder's PR back to its builder. The PR goes
// to draft. The builder marks it ready again to start another round;
// a human push can also start one within the review limit.
func (t *txn) changesRequested(it Item, reason string) {
	if !it.State.HoldsSlot() && t.active >= t.cfg.WIPLimit {
		// An inactive item (awaiting-merge, needs-human) must not take
		// an active slot the repo does not have. Cleanup stays
		// immediate: the PR still goes to draft, and a human re-queues it.
		t.move(it, StateNeedsHuman, reason+"; the repo is at its WIP limit, so re-queue when a slot frees", false)
		t.effect(Effect{Kind: EffectConvertToDraft, Item: it.Key()})
		return
	}
	t.move(it, StateChangesRequested, reason, false)
	t.effect(Effect{Kind: EffectConvertToDraft, Item: it.Key()})
}

// invalidateReview handles a push or a retarget. Only a human's push
// starts another review; a builder hands off by marking the PR ready.
func (t *txn) invalidateReview(item *Item, w WebhookInput, human bool) {
	if item == nil || item.Kind != KindPR {
		t.skip("not a loop PR")
		return
	}
	humanPush := human && w.Action == "synchronize"
	assigned := t.repo.isBuilderNamed(w.SenderID, item.Builder)
	switch {
	case item.State == StateNeedsHuman && w.Action == "synchronize" && w.SHA != "" &&
		t.f.UnattributedHead != "" && t.f.PR != nil && t.f.PR.Open && w.SHA == t.f.PR.HeadSHA:
		// The earlier notification saw this head but could not name its
		// pusher. Only its own signed event can resolve that escalation.
		if !assigned && !humanPush {
			t.skip("push still needs a human")
			return
		}
		if t.active >= t.cfg.WIPLimit {
			// Keep the verified sender on a same-state row. Reconciliation
			// rechecks the live head, permissions and capacity on every tick.
			if t.f.DeferredPusher == w.SenderID && t.f.UnattributedHead == w.SHA {
				t.skip("push waiting for WIP")
				return
			}
			t.res.Reason = "verified push waiting for WIP"
			t.res.Changes = append(t.res.Changes, Change{Item: *item, To: item.State, EscalatedFrom: item.EscalatedFrom, Reason: t.res.Reason})
			t.effect(Effect{Kind: EffectStateLabel, Item: item.Key(), State: item.State, SHA: w.SHA, BaseRef: w.BaseRef, DeferredPusher: w.SenderID})
			return
		}
	case item.State == StateReview, item.State == StateAwaitingMerge, item.State == StateMerging:
	case item.State == StateChangesRequested && humanPush:
	default:
		t.skip("%s in %s", w.Action, item.State)
		return
	}
	// Ready may arrive before a push or retarget already covered by the
	// accepted revision. Compare against the live base, not the edit's
	// destination. Only the assigned builder and humans get the push exception.
	var unattributed string
	acceptedHead, acceptedBase := t.f.ReviewedSHA, t.f.ReviewedBase
	if item.State == StateReview {
		acceptedHead, acceptedBase = t.f.ReviewHead, t.f.ReviewBase
	}
	if pr := t.f.PR; pr != nil && w.Action == "synchronize" && w.SHA != pr.HeadSHA {
		if item.State == StateChangesRequested || (pr.HeadSHA == acceptedHead && pr.BaseRef == acceptedBase) {
			t.skip("push is not for the current head")
			return
		}
		// A different live revision needs attention, but the old delivery
		// cannot identify its sender, even if that delivery was human.
		unattributed = pr.HeadSHA
		humanPush, assigned = false, false
	}
	if pr := t.f.PR; item.State != StateNeedsHuman && pr != nil && acceptedBase != "" && acceptedBase == pr.BaseRef {
		if w.Action == "edited" || ((assigned || humanPush) && item.State != StateChangesRequested && w.SHA != "" && w.SHA == acceptedHead) {
			t.skip("revision already handed off for review")
			return
		}
	}
	if item.State != StateMerging { // move withdraws approval and disables auto-merge there
		t.effect(Effect{Kind: EffectDisableAutoMerge, Item: item.Key()})
	}
	if item.State == StateReview && t.f.OpenRun != nil {
		t.effect(Effect{Kind: EffectDestroyMachine, Item: item.Key(), RunID: t.f.OpenRun.ID})
	}
	switch {
	case w.Action == "edited":
		t.returnForHandoff(*item, "base changed; mark ready when done")
	case unattributed != "":
		t.move(*item, StateNeedsHuman, "head moved; waiting for the current push to identify its sender", false)
		t.res.MarkUnattributedPush(item.Key(), unattributed)
	case humanPush && t.f.PR != nil && (w.BaseRef == "" || w.BaseRef != t.f.PR.BaseRef || w.BaseRef != t.cfg.DefaultBranch):
		t.returnForHandoff(*item, "human push is not on the accepted default base; mark ready when done")
	case humanPush && t.f.PR != nil && t.f.PR.Draft:
		const reason = "human push on a draft; the assigned builder must mark the PR ready for review"
		t.returnForHandoff(*item, reason)
		if item.Builder != "" {
			t.effect(Effect{Kind: EffectMention, Item: item.Key(), State: StateChangesRequested, Text: reason})
		}
	case humanPush:
		t.reviewAgain("pushed by a human")
		if t.res.Changes[0].To == StateReview {
			t.effect(Effect{Kind: EffectSetStatus, Item: item.Key(), SHA: w.SHA, Status: StatusPending,
				Text: "waiting for review of the new head"})
		}
	default:
		if assigned {
			t.changesRequested(*item, "head moved; mark ready when done")
			return
		}
		t.move(*item, StateNeedsHuman, "pushed by someone other than the builder or a human", false)
		if item.State == StateMerging && w.Action == "synchronize" && w.SHA != "" {
			// Remember the untrusted head: a later signed push by the
			// builder or a human resolves this hold through a fresh
			// handoff or review. It never restores a withdrawn approval.
			t.res.MarkUnattributedPush(item.Key(), w.SHA)
		}
	}
}

func (t *txn) prClosed(item *Item, w WebhookInput) {
	if item == nil || item.Kind != KindPR {
		t.skip("not a loop PR")
		return
	}
	if item.State.Terminal() {
		t.skip("PR already %s", item.State)
		return
	}
	if t.f.OpenRun != nil && t.f.OpenRun.Stage == config.StageReview {
		t.effect(Effect{Kind: EffectDestroyMachine, Item: item.Key(), RunID: t.f.OpenRun.ID})
	}
	issue := t.f.Linked
	if !w.Merged {
		t.move(*item, StateClosed, "PR closed without merging", false)
		if issue != nil && !issue.State.Terminal() {
			it := *issue
			t.move(it, StateNeedsHuman, fmt.Sprintf("PR #%d was closed without merging", item.Number), false)
			t.fixEscalation(it.Key(), StateReady)
		}
		return
	}
	if item.State == StateMerging {
		if t.cfg.MergeOnly() {
			t.merged = true
			// No deploy or validate stage (#89): the repo ships from its
			// default branch through its own CI, so a merge ends the work.
			t.move(*item, StateDone, "merged; this repo has no deploy or validate stage", false)
			if issue != nil && !issue.State.Terminal() {
				t.move(*issue, StateDone, "merged; this repo has no deploy or validate stage", false)
			}
			return
		}
		t.move(*item, StateMerged, "merged", false)
		return
	}
	// The tick replays a merge it finds on GitHub when the webhook never
	// came. If the webhook was only late, it arrives after the replay and
	// must not read as a second merge from outside the loop.
	switch item.State {
	case StateMerged, StateValidating, StateAwaitingProdApproval, StatePromoting:
		t.skip("PR already merged (%s)", item.State)
		return
	}
	t.move(*item, StateNeedsHuman, "merged outside the loop", false)
	if issue != nil && !issue.State.Terminal() {
		t.move(*issue, StateNeedsHuman, fmt.Sprintf("PR #%d was merged outside the loop", item.Number), false)
	}
}

// fixEscalation overrides where a needs-human item re-queues to.
func (t *txn) fixEscalation(k Key, to State) {
	for i := range t.res.Changes {
		if t.res.Changes[i].Item.Key() == k {
			t.res.Changes[i].EscalatedFrom = to
		}
	}
}

func (t *txn) workflowRun(item *Item, w WebhookInput) {
	if t.cfg.MergeOnly() {
		// No deploy workflows are named, so an unnamed run (empty workflow)
		// would otherwise match the empty dev or prod workflow below.
		t.skip("this repo has no deploy workflow")
		return
	}
	if item == nil || item.Kind != KindPR {
		t.skip("no loop PR for %s", short(w.SHA))
		return
	}
	pr := t.f.PR
	if pr == nil || pr.MergeSHA == "" || w.SHA != pr.MergeSHA {
		t.skip("workflow run is for %s, not the merge %s", short(w.SHA), mergeSHA(pr))
		return
	}
	if w.Branch != t.cfg.DefaultBranch {
		t.skip("workflow run on %s", w.Branch)
		return
	}
	if !w.SameRepo || (w.RunEvent != "push" && w.RunEvent != "workflow_dispatch") {
		t.skip("workflow run from %s, not a push or dispatch in this repository", w.RunEvent)
		return
	}
	// chuck dispatches deploy-prod after committing promoting, so its run
	// is newer than the state. An older dispatch, a human's manual run for
	// the same sha, did not come from this promotion. The minute allows
	// for skew between chuck's clock and GitHub's.
	if w.RunEvent == "workflow_dispatch" && w.RunCreated.Before(item.StateSince.Add(-RunClockSkew)) {
		t.skip("dispatched run from %s, before %s", w.RunCreated.UTC().Format(time.RFC3339), item.State)
		return
	}
	ok := w.Conclusion == "success"
	switch {
	case w.Workflow == t.cfg.Deploy.DevWorkflow && item.State == StateMerged:
		if ok {
			t.move(*item, StateValidating, "deployed to dev", true)
		} else {
			t.move(*item, StateNeedsHuman, "deploy-dev "+w.Conclusion, false)
		}
	case w.Workflow == t.cfg.Deploy.ProdWorkflow && item.State == StatePromoting:
		if !ok {
			t.move(*item, StateNeedsHuman, "deploy-prod "+w.Conclusion, false)
			return
		}
		t.move(*item, StateDone, "deployed to production", false)
		if issue := t.f.Linked; issue != nil && !issue.State.Terminal() {
			t.move(*issue, StateDone, "deployed to production", false)
			if t.cfg.Ratchet && issue.RatchetOf == 0 {
				t.effect(Effect{Kind: EffectOpenRatchetIssue, Item: issue.Key()})
			}
		}
	default:
		t.skip("workflow %s in %s", w.Workflow, item.State)
	}
}

// RunClockSkew is how far GitHub's clock may run behind chuck's when a
// run's creation time is compared with a state's.
const RunClockSkew = time.Minute

func mergeSHA(pr *PRFacts) string {
	if pr == nil {
		return "none"
	}
	return short(pr.MergeSHA)
}

// --- verdicts ---

func (t *txn) verdict(v VerdictInput) {
	it := t.item
	want, ok := stageFor(it.State)
	if !ok || want != v.Stage {
		t.skip("%s verdict, but the item is %s", v.Stage, it.State)
		return
	}
	switch {
	case t.f.OpenRun == nil:
		t.skip("verdict from run %d, but no run is open", v.RunID)
		return
	case t.f.OpenRun.ID != v.RunID:
		t.skip("verdict from run %d, but run %d is open", v.RunID, t.f.OpenRun.ID)
		return
	}
	if v.SameAttempt {
		// Relaunch is not a handoff. Only re-record a matching revision.
		if v.Stage == config.StageReview && t.reviewMoved() {
			t.returnForHandoff(it, "head or base changed before review retry; mark ready when done")
			return
		}
		t.move(it, it.State, "relaunch as the same attempt: "+v.Err, true)
		return
	}
	if v.Verdict == nil {
		// A worker that died without a verdict may have run past a push
		// whose webhook has not arrived: check the revision here too.
		if v.Stage == config.StageReview && t.reviewMoved() {
			t.returnForHandoff(it, "head or base changed before the review failed; mark ready when done")
			return
		}
		t.stageError(v)
		return
	}
	switch v.Stage {
	case config.StageIntake:
		t.intakeVerdict(v.Verdict.Intake)
	case config.StageReview:
		t.reviewVerdict(v.Verdict.Review)
	case config.StageValidate:
		t.validateVerdict(v.Verdict.Validate)
	}
}

func (t *txn) stageError(v VerdictInput) {
	it := t.item
	t.move(it, StateNeedsHuman, fmt.Sprintf("%s failed: %s", v.Stage, v.Err), false)
}

func (t *txn) intakeVerdict(v *IntakeVerdict) {
	it := t.item
	if v == nil {
		t.move(it, StateNeedsHuman, "intake verdict missing", false)
		return
	}
	if v.Outcome != "ready_for_approval" {
		t.move(it, StateNeedsHuman, "intake needs clarification: "+strings.Join(v.Questions, "; "), false)
		return
	}
	if len(t.f.IssueCriteria) == 0 && len(v.SubIssues) == 0 {
		t.move(it, StateNeedsHuman, "intake reported ready, but the issue has no AC-n criteria and no sub-issues", false)
		return
	}
	var missing []string
	for _, s := range t.f.Supersedes {
		if !slices.Contains(t.f.SuiteTests, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		t.move(it, StateNeedsHuman, "Supersedes names tests that do not exist: "+strings.Join(missing, ", "), false)
		return
	}
	// Sub-issue numbers are the worker's word; only ones GitHub lists as
	// this issue's sub-issues may enter the loop.
	var unknown []string
	for _, n := range v.SubIssues {
		if !slices.Contains(t.f.SubIssues, n) {
			unknown = append(unknown, fmt.Sprintf("#%d", n))
		}
	}
	if len(unknown) > 0 {
		t.move(it, StateNeedsHuman, "intake reported sub-issues GitHub does not list under this issue: "+strings.Join(unknown, ", "), false)
		return
	}
	t.move(it, StateAwaitingApproval, "criteria written", false)
	for _, n := range v.SubIssues {
		if n == it.Number || slices.Contains(t.f.SubIssuesKnown, n) {
			continue
		}
		t.move(Item{Kind: KindIssue, Number: n}, StateAwaitingApproval, fmt.Sprintf("sub-issue of #%d", it.Number), false)
	}
}

// reviewMoved also catches a push between handoff and worker checkout,
// even if the worker reports the new head before its webhook arrives.
// Older reviews without a recorded revision still get the verdict checks.
func (t *txn) reviewMoved() bool {
	pr := t.f.PR
	return t.f.ReviewHead != "" && (pr == nil || pr.HeadSHA != t.f.ReviewHead ||
		(t.f.ReviewBase != "" && pr.BaseRef != t.f.ReviewBase))
}

func (t *txn) reviewVerdict(v *ReviewVerdict) {
	it := t.item
	if t.reviewMoved() {
		t.returnForHandoff(it, "head or base changed since handoff; mark ready when done")
		return
	}
	if v == nil || v.Outcome != "posted" {
		t.move(it, StateNeedsHuman, "review failed", false)
		return
	}
	// The sha the review reports is checked against GitHub's head here, so
	// every later "head = reviewed sha" check rests on GitHub, not on the
	// worker's word.
	if pr := t.f.PR; pr == nil || v.ReviewedSHA != pr.HeadSHA {
		head := ""
		if pr != nil {
			head = pr.HeadSHA
		}
		reason := fmt.Sprintf("review was of %s, but the head is %s", short(v.ReviewedSHA), short(head))
		if it.Builder != "" {
			// chuck never starts a review of a builder's PR on its own:
			// the builder marks it ready when its head is done.
			t.changesRequested(it, reason+"; mark ready when done")
			return
		}
		t.reviewAgain(reason)
		return
	}
	if v.FindingsCount > 0 && (t.f.ReviewSaysClean || v.CommentURL == "") {
		// The comment says the head is clean, or the review posted none
		// (pr-review at a stop condition with nothing High posts nothing
		// but still counts what it withheld), so a builder has nothing to
		// fix: the findings are ones the review counted but did not post.
		// The prompt counts only findings that cleared pr-review's
		// confidence bar, so a clean comment should come with 0; when the
		// two disagree, a round back to the builder would only re-review
		// the same head, so the PR waits for a human instead (holds names
		// why).
		t.readyToMerge(it, t.f.PR, v)
		return
	}
	if v.FindingsCount > 0 {
		if it.Builder == "" {
			// Only a builder writes code; chuck never pushes to a PR.
			t.move(it, StateNeedsHuman, fmt.Sprintf("review posted, %d findings, and no builder is assigned to fix them",
				v.FindingsCount), false)
			return
		}
		// The review run has posted its findings and the builder fixes
		// them. chuck never pushes to a builder's branch.
		t.changesRequested(it, fmt.Sprintf("review posted, %d findings; %s fixes them and marks the PR ready",
			v.FindingsCount, it.Builder))
		return
	}
	t.readyToMerge(it, t.f.PR, v)
}

// readyToMerge is a clean review of the PR's head. chuck merges it with no
// human only when every fact in holds is clear; otherwise chuck/loop goes
// pending on that head, naming what holds it, and a human's approval of it
// (approveMerge) merges. A PR whose base is wrong goes back instead, since
// no approval could merge it.
func (t *txn) readyToMerge(it Item, pr *PRFacts, v *ReviewVerdict) {
	if !pr.Open {
		t.move(it, StateNeedsHuman, "review clean, but the PR is not open", false)
		return
	}
	if pr.Draft {
		t.returnForHandoff(it, "review clean, but the PR is a draft; mark ready when done")
		return
	}
	reviewedBase := ""
	if t.f.OpenRun != nil {
		reviewedBase = t.f.OpenRun.BaseRef
	}
	if why := t.baseProblem(pr, reviewedBase); why != "" {
		t.returnForHandoff(it, "review clean, but "+why)
		return
	}
	if held := t.holds(pr, v); len(held) > 0 {
		reason := "waiting for human approval: " + strings.Join(held, "; ")
		t.move(it, StateAwaitingMerge, reason, false)
		t.effect(Effect{Kind: EffectSetStatus, Item: it.Key(), SHA: pr.HeadSHA, Status: StatusPending, Text: truncate(reason, 140)})
		return
	}
	t.move(it, StateMerging, "review clean, no risk paths: merging "+short(pr.HeadSHA), false)
	t.approveOrWait(it, pr, "reviewed clean; no risk paths")
}

// approveOrWait approves the head of a PR that just moved to merging (the
// last change of this result), or,
// while another PR is on dev, sets chuck/loop pending and leaves it in
// merging (#193): merges take turns on dev, so each check tests its own
// merge and no deploy cancels another's. The tick approves it once dev is
// free (mergeWhenDevFree).
func (t *txn) approveOrWait(it Item, pr *PRFacts, reason string) {
	if why := t.devBusy(); why != "" {
		t.res.Changes[len(t.res.Changes)-1].Reason += "; " + why
		t.effect(Effect{Kind: EffectSetStatus, Item: it.Key(), SHA: pr.HeadSHA, BaseRef: pr.BaseRef, Status: StatusPending, Text: why})
		return
	}
	t.approveHead(it, pr, reason)
}

// devBusy says which PR a merge waits for, or "" when dev is free.
func (t *txn) devBusy() string {
	if t.cfg.MergeOnly() || len(t.f.OnDev) == 0 {
		return ""
	}
	return fmt.Sprintf("waiting for #%d to finish on dev", t.f.OnDev[0])
}

// mergeWhenDevFree approves a PR waiting in merging once no other PR is on
// dev. It approves only the head and base the review saw, as when it
// moved to merging; a push or retarget meanwhile has its own event, which
// takes the PR out of merging. It reports whether it approved, or what
// the PR still waits for.
func (t *txn) mergeWhenDevFree(it Item) (approved bool, wait string) {
	pr := t.f.PR
	if it.Kind != KindPR || it.State != StateMerging || pr == nil || !pr.Open || pr.LoopStatus == StatusSuccess {
		return false, ""
	}
	if why := t.devBusy(); why != "" {
		return false, why
	}
	if pr.Draft || pr.HeadSHA == "" || pr.HeadSHA != t.f.ReviewedSHA || t.baseProblem(pr, t.f.ReviewedBase) != "" {
		return false, ""
	}
	if !t.f.WaitApproved {
		// Nothing but a clean review approved this head, hours ago maybe:
		// the facts that hold a merge for a human must still be clear.
		// The review's own facts (its comment, findings, skills) are fixed.
		if held := t.factHolds(pr); len(held) > 0 {
			reason := "waiting for human approval: " + strings.Join(held, "; ")
			t.move(it, StateAwaitingMerge, reason, false)
			t.effect(Effect{Kind: EffectSetStatus, Item: it.Key(), SHA: pr.HeadSHA, BaseRef: pr.BaseRef, Status: StatusPending, Text: truncate(reason, 140)})
			return true, ""
		}
	}
	t.res.Reason = "dev is free: merging " + short(pr.HeadSHA)
	t.approveHead(it, pr, "reviewed head approved; dev is free")
	return true, ""
}

func (t *txn) approveHead(it Item, pr *PRFacts, reason string) {
	t.effect(Effect{Kind: EffectSetStatus, Item: it.Key(), SHA: pr.HeadSHA, BaseRef: pr.BaseRef, Status: StatusSuccess, Text: reason})
	t.effect(Effect{Kind: EffectEnableAutoMerge, Item: it.Key(), SHA: pr.HeadSHA, BaseRef: pr.BaseRef})
}

// holds lists why a clean review of the head still needs a human's
// approval, or nothing when chuck merges it alone. Each is a fact code
// can check, never a model's confidence: the repo has turned auto_merge
// on, the PR changes no risk path (and GitHub listed all its files), the
// review's own comment says the head is clean (so a review that withheld
// findings, or posted none, holds) and the review counted no finding that
// comment leaves out, the review ran every skill it was
// asked to, and no check on the head had failed when the review ended.
// GitHub's auto-merge then waits only for the checks the repo's ruleset
// requires.
// A builder cannot change auto_merge or the risk paths: loop.json is a
// risk path and owned in CODEOWNERS.
func (t *txn) holds(pr *PRFacts, v *ReviewVerdict) []string {
	var why []string
	if risk := t.riskPaths(); len(risk) > 0 {
		why = append(why, "risk paths "+strings.Join(risk, ", "))
	}
	switch {
	case !t.f.ReviewSaysClean && v != nil && v.CommentURL == "":
		why = append(why, "the review posted no comment of its own")
	case !t.f.ReviewSaysClean:
		why = append(why, "the review's comment does not say no issues were found at the head")
	case v != nil && v.FindingsCount > 0:
		noun := "findings"
		if v.FindingsCount == 1 {
			noun = "finding"
		}
		why = append(why, fmt.Sprintf("the review counted %d %s its comment does not list", v.FindingsCount, noun))
	}
	if v != nil && len(v.SkillsNotRun) > 0 {
		// The skill names are the worker's words, so only the count shows.
		why = append(why, fmt.Sprintf("the review did not run %d of its skills", len(v.SkillsNotRun)))
	}
	if pr.ChecksFailed {
		why = append(why, "a check on the head failed")
	}
	if !t.cfg.AutoMerge {
		why = append(why, "auto_merge is off")
	}
	return why
}

// factHolds are the holds that can change after the review: the risk
// paths (loop.json can change), auto_merge, and a failed check on the head.
func (t *txn) factHolds(pr *PRFacts) []string {
	var why []string
	if risk := t.riskPaths(); len(risk) > 0 {
		why = append(why, "risk paths "+strings.Join(risk, ", "))
	}
	if pr.ChecksFailed {
		why = append(why, "a check on the head failed")
	}
	if !t.cfg.AutoMerge {
		why = append(why, "auto_merge is off")
	}
	return why
}

// baseProblem says why the PR must not merge on the base it has, or "":
// chuck merges only into the default branch, and only a diff the review
// saw (the base it ran against, empty for a review recorded before chuck
// wrote it).
func (t *txn) baseProblem(pr *PRFacts, reviewedBase string) string {
	switch {
	case t.cfg.DefaultBranch == "" || pr.BaseRef != t.cfg.DefaultBranch:
		return fmt.Sprintf("the PR's base %q is not %q", truncate(pr.BaseRef, 100), t.cfg.DefaultBranch)
	case pr.BaseRef != reviewedBase:
		return fmt.Sprintf("the review was against base %q, not %q", truncate(reviewedBase, 100), pr.BaseRef)
	}
	return ""
}

// returnForHandoff sends a PR needing a fresh handoff to its builder, or a
// human when it has none.
func (t *txn) returnForHandoff(it Item, reason string) {
	if it.Builder == "" {
		t.move(it, StateNeedsHuman, reason, false)
		return
	}
	t.changesRequested(it, reason)
}

// reviewAgain sends the PR back to review, unless that would pass the
// review_rounds cap.
func (t *txn) reviewAgain(reason string) {
	it := t.item
	if !it.State.HoldsSlot() && t.active >= t.cfg.WIPLimit {
		t.move(it, StateNeedsHuman, reason+"; the repo is at its WIP limit, so re-queue when a slot frees", false)
		return
	}
	if rounds := t.f.Attempts[config.StageReview]; rounds >= t.cfg.Limits.ReviewRounds {
		t.move(it, StateNeedsHuman, fmt.Sprintf("%s, but %d of %d review rounds are used", reason, rounds, t.cfg.Limits.ReviewRounds), false)
		return
	}
	t.move(it, StateReview, reason, true)
}

// tooManyFiles is the risk "path" a PR whose file list GitHub truncated
// reports: chuck cannot see what it changes, so it fails closed.
const tooManyFiles = "(3000 or more files; GitHub lists no more)"

func (t *txn) riskPaths() []string {
	if t.f.PR == nil {
		return nil
	}
	if t.f.PR.TooManyFiles {
		return []string{tooManyFiles}
	}
	files := append(append([]string(nil), t.f.PR.ChangedFiles...), t.f.PR.PreviousNames...)
	hit := t.cfg.RiskPathsHit(files)
	for i, f := range hit {
		hit[i] = showPath(f)
	}
	return hit
}

// showPath is a file name as a reason shows it. A builder picks the name,
// and git allows line breaks and control characters in one, so a name that
// holds any is quoted with them escaped (#106).
func showPath(f string) string {
	if strings.ContainsFunc(f, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return strconv.Quote(f)
	}
	return f
}

func (t *txn) validateVerdict(v *ValidateVerdict) {
	it := t.item
	if v == nil {
		t.move(it, StateNeedsHuman, "validate verdict missing", false)
		return
	}
	var why []string
	reported := map[string]string{}
	for _, c := range v.Criteria {
		reported[c.ID] = c.Result
	}
	if len(t.f.IssueCriteria) == 0 {
		why = append(why, "the issue has no AC-n criteria")
	}
	for _, id := range t.f.IssueCriteria {
		switch r, ok := reported[id]; {
		case !ok:
			why = append(why, id+" not reported")
		case r != "pass":
			why = append(why, id+" "+r)
		}
	}
	ran := map[string]bool{}
	for _, r := range v.Regressions {
		ran[r.Name] = true
		if r.Result != "pass" {
			why = append(why, "regression "+r.Name+" "+r.Result)
		}
	}
	for _, f := range t.cfg.Validate.Smoke {
		if !ran[f] {
			why = append(why, "smoke flow "+f+" not reported")
		}
	}
	if len(v.Regressions) < len(t.cfg.Validate.Smoke)+1 {
		why = append(why, "the e2e suite was not reported")
	}
	if v.Outcome != "pass" {
		why = append(why, "outcome "+v.Outcome)
	}
	if pr := t.f.PR; pr == nil || v.TestedSHA != pr.MergeSHA {
		why = append(why, fmt.Sprintf("tested %s, not the deployed %s", short(v.TestedSHA), mergeSHA(t.f.PR)))
	}
	if len(why) > 0 {
		t.move(it, StateNeedsHuman, "validation: "+strings.Join(dedupe(why), "; "), false)
		return
	}
	if risk := t.riskPaths(); len(risk) > 0 {
		t.move(it, StateAwaitingProdApproval, "criteria pass; risk paths "+strings.Join(risk, ", "), false)
		return
	}
	if !t.cfg.AutoPromote {
		t.move(it, StateAwaitingProdApproval, "criteria pass; auto_promote is off", false)
		return
	}
	t.move(it, StatePromoting, "criteria pass", false)
	t.dispatchProd()
}

func (t *txn) dispatchProd() {
	sha := ""
	if t.f.PR != nil {
		sha = t.f.PR.MergeSHA
	}
	t.effect(Effect{Kind: EffectDispatchWorkflow, Item: t.item.Key(), Workflow: t.cfg.Deploy.ProdWorkflow, SHA: sha})
}

// --- dashboard ---

func (t *txn) dashboard(item *Item, a DashboardInput) {
	if a.Action != ActionStartIntake || a.RatchetOf == 0 {
		// Only OpenRatchetIssue acts as chuck; every button needs a human.
		if !t.repo.isHuman(a.ActorID) {
			t.skip("%s by a non-human", a.Action)
			return
		}
	}
	switch a.Action {
	case ActionStartIntake:
		t.startIntake(item, a.Number, a.RatchetOf)
	case ActionApprove:
		t.approve(item)
	case ActionUnapprove:
		t.unapprove(item, "approval withdrawn by "+a.Actor)
	case ActionRelease:
		t.release(item, a.Actor)
	case ActionCloseApproach:
		t.closeApproach(item, a.Actor)
	case ActionReintake:
		if !t.is(item, KindIssue, StateAwaitingApproval) {
			return
		}
		t.move(*item, StateIntake, "answered by "+a.Actor+"; intake reads the issue again", true)
	case ActionSendBack:
		if !t.is(item, KindPR, StateAwaitingMerge) {
			return
		}
		if item.Builder == "" {
			t.skip("no builder to send it back to")
			return
		}
		t.effect(Effect{Kind: EffectDisableAutoMerge, Item: item.Key()})
		t.changesRequested(*item, "sent back by "+a.Actor+" with feedback on the PR")
	case ActionPromote:
		t.promote(item)
	case ActionApproveMerge:
		t.approveMerge(item, a.SHA)
	case ActionRunStage:
		t.runStage(item, a.Stage)
	case ActionRequeue:
		t.requeue(item)
	case ActionCloseOut:
		if !t.is(item, "", StateNeedsHuman) {
			return
		}
		t.move(*item, StateClosed, "closed out by "+a.Actor, false)
	case ActionCancelRun:
		if item == nil || t.f.OpenRun == nil {
			t.skip("no run is open")
			return
		}
		if a.RunID != 0 && a.RunID != t.f.OpenRun.ID {
			t.skip("run %d is not the open run %d", a.RunID, t.f.OpenRun.ID)
			return
		}
		run := t.f.OpenRun
		t.effect(Effect{Kind: EffectDestroyMachine, Item: item.Key(), RunID: run.ID})
		t.verdict(VerdictInput{RunID: run.ID, Stage: run.Stage, Attempt: run.Attempt, Err: "cancelled by " + a.Actor})
	default:
		t.skip("unknown action %s", a.Action)
	}
}

func (t *txn) runStage(item *Item, stage config.Stage) {
	if item == nil || item.PendingStage == "" {
		t.skip("no stage is pending")
		return
	}
	if item.PendingStage != stage {
		t.skip("%s is pending, not %s", item.PendingStage, stage)
		return
	}
	if t.f.OpenRun != nil {
		t.skip("run %d is still open", t.f.OpenRun.ID)
		return
	}
	launch := Effect{Kind: EffectLaunch, Item: item.Key(), Stage: stage}
	if stage == config.StageReview {
		if t.reviewMoved() {
			t.returnForHandoff(*item, "head or base changed before manual review; mark ready when done")
			return
		}
		launch.SHA, launch.BaseRef = t.f.ReviewHead, t.f.ReviewBase
	}
	c := Change{Item: *item, To: item.State, Reason: "run " + string(stage)}
	t.res.Changes = append(t.res.Changes, c)
	t.effect(launch)
	t.res.Reason = c.Reason
}

// release takes an issue back from its builder before the handoff (#184).
// It waits for a person, holding no slot, so the next ready issue starts;
// Re-queue puts it back in ready, still approved.
func (t *txn) release(item *Item, actor string) {
	if !t.is(item, KindIssue, StateBuilding) {
		return
	}
	t.move(*item, StateNeedsHuman, "taken back from "+builderName(item.Builder)+" by "+actor, false)
	t.escalatedFromReady()
	t.unlabelBuilder(*item)
}

func builderName(b string) string {
	if b == "" {
		return "its builder"
	}
	return b
}

// unlabelBuilder takes builder:<name> off an issue that waits for a builder
// again: the label is what tells a builder the work is its own.
func (t *txn) unlabelBuilder(it Item) {
	if it.Builder != "" {
		t.effect(Effect{Kind: EffectBuilderUnlabel, Item: it.Key(), Text: it.Builder})
	}
}

func (t *txn) requeue(item *Item) {
	if !t.is(item, "", StateNeedsHuman) {
		return
	}
	to := item.EscalatedFrom
	if to == "" || to == StateNeedsHuman || to.Terminal() {
		t.skip("nothing to re-queue to")
		return
	}
	if !slices.Contains(States, to) {
		t.skip("nothing to re-queue to: %s is no longer a loop state", to)
		return
	}
	if to == StateBuilding && (item.Builder == "" || t.active >= t.cfg.WIPLimit) {
		// chuck no longer builds, and with no slot free the builder may not
		// have it back now (#184): the item waits in ready instead.
		to = StateReady
	}
	// A stale tick escalates without stopping the Machine, so a worker can
	// still be running. Re-queueing then would start a second one on the
	// same branch; cancel the run first.
	if t.f.OpenRun != nil {
		t.skip("run %d is still open; cancel it before re-queueing", t.f.OpenRun.ID)
		return
	}
	if t.f.UnattributedHead != "" {
		t.skip("waiting for a signed push and a free review slot")
		return
	}
	if to == StateMerging {
		to = StateAwaitingMerge
	}
	// Checking a merged PR again (#189) takes no slot: validating does not
	// hold one, so only a state before the merge waits for WIP. It takes
	// a turn on dev instead (#193), like a merge.
	if to.HoldsSlot() && t.active >= t.cfg.WIPLimit {
		t.skip("WIP limit %d reached", t.cfg.WIPLimit)
		return
	}
	if why := t.devBusy(); to.OnDev() && why != "" {
		t.skip("%s", why)
		return
	}
	if item.EscalatedFrom == StateMerging {
		// Withdrawal left failure on the approved commit. Reopen the
		// gate only for that reviewed diff; never restore success here.
		pr := t.f.PR
		if pr == nil || !pr.Open || pr.HeadSHA == "" || pr.HeadSHA != t.f.ReviewedSHA || t.baseProblem(pr, t.f.ReviewedBase) != "" {
			t.skip("cannot re-queue: PR no longer open on the reviewed head and base")
			return
		}
		const reason = "re-queued; a fresh merge approval is required"
		t.move(*item, StateAwaitingMerge, reason, false)
		// Preserve the origin if opening this gate itself escalates:
		// the next re-queue must retry pending, not bypass a failure.
		t.fixEscalation(item.Key(), StateMerging)
		t.effect(Effect{Kind: EffectSetStatus, Item: item.Key(), SHA: pr.HeadSHA, Status: StatusPending, Text: reason})
		return
	}
	// building waits for the builder's handoff: nothing to launch.
	t.move(*item, to, "re-queued", to != StateBuilding)
	if to == StateReady {
		// Also after Take it back: its own unlabel may have failed, and
		// this newer row ends its retries.
		t.unlabelBuilder(*item)
	}
}

// --- tick ---

func (t *txn) tick() {
	it := t.item
	if it.State == StateUnstaffed {
		if len(t.cfg.Builders) > 0 {
			t.move(it, StateReady, "the repo's loop.json now names a builder", false)
			return
		}
		t.skip("waiting for a builder: the repo's loop.json names none")
		return
	}
	if why := retired(it); why != "" {
		t.move(it, StateNeedsHuman, why, false)
		return
	}
	if t.conflicted(it) {
		return
	}
	approved, wait := t.mergeWhenDevFree(it)
	if approved {
		return
	}
	stale := time.Duration(t.cfg.Limits.StaleHours) * time.Hour
	if waitsOnBuilder(it) && stale > 0 {
		t.builderStale(it, stale)
		return
	}
	if it.State.Active() && stale > 0 && t.now.Sub(it.StateSince) > stale {
		t.move(it, StateNeedsHuman, fmt.Sprintf("stale: %s for more than %dh", it.State, t.cfg.Limits.StaleHours), false)
		return
	}
	if wait != "" {
		t.skip("%s", wait)
		return
	}
	t.skip("nothing to do")
}

// conflicted sends back a PR that GitHub says conflicts with its base
// (#172): no merge can land it, and only a new head can fix it, so it
// goes to its builder the way a push does, with its approval withdrawn
// and auto-merge off, or to a human when it has no builder. It reports
// whether it did. Unknown is not a conflict: the next tick reads it again.
func (t *txn) conflicted(it Item) bool {
	pr := t.f.PR
	if it.Kind != KindPR || pr == nil || !pr.Open || !pr.Conflict || pr.Number != it.Number {
		return false
	}
	switch it.State {
	case StateReview, StateAwaitingMerge, StateMerging:
	default:
		return false
	}
	if it.State != StateMerging { // leaving merging withdraws approval and disables auto-merge
		t.effect(Effect{Kind: EffectDisableAutoMerge, Item: it.Key()})
	}
	if it.State == StateReview && t.f.OpenRun != nil {
		t.effect(Effect{Kind: EffectDestroyMachine, Item: it.Key(), RunID: t.f.OpenRun.ID})
	}
	base := RefName(pr.BaseRef)
	reason := fmt.Sprintf("conflicts with its base branch %s at %s", base, short(pr.HeadSHA))
	if it.Builder == "" {
		t.move(it, StateNeedsHuman, reason+"; no builder is assigned to merge "+base+" in", false)
		return true
	}
	t.changesRequested(it, reason+"; "+it.Builder+" merges "+base+" in and marks the PR ready")
	if t.res.Changes[len(t.res.Changes)-1].To == StateChangesRequested {
		// State is the state it left: only merging had an approval to withdraw.
		t.effect(Effect{Kind: EffectConflict, Item: it.Key(), State: it.State, SHA: pr.HeadSHA, BaseRef: pr.BaseRef, Text: it.Builder})
	}
	return true
}

// UnnamedRef is what RefName gives for a branch name it will not repeat.
const UnnamedRef = "(its base branch)"

// RefName is a branch name for a reason or a comment: as it is when it is
// made only of characters a plain branch name uses, otherwise UnnamedRef,
// so no GitHub text can shape what chuck writes.
func RefName(ref string) string {
	if ref == "" || len(ref) > 100 {
		return UnnamedRef
	}
	for _, r := range ref {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-', r == '/':
		default:
			return UnnamedRef
		}
	}
	return ref
}

// retired is why an item sits where the loop no longer goes, or "": a
// state chuck dropped (sweep, #73), or building with no builder, which was
// chuck's own build stage. Items stored before #73 can be there.
func retired(it Item) string {
	if !slices.Contains(States, it.State) {
		return fmt.Sprintf("%s is no longer a loop state", it.State)
	}
	if it.State == StateBuilding && it.Builder == "" {
		return "building with no builder: chuck no longer builds"
	}
	return ""
}

// waitsOnBuilder reports whether the item is waiting for its assigned
// builder: an issue in building before its handoff, or a PR in
// changes-requested before the builder marks it ready again.
func waitsOnBuilder(it Item) bool {
	return it.Builder != "" && (it.State == StateBuilding || it.State == StateChangesRequested)
}

// builderStale gives a quiet builder one nudge, then escalates. The nudge
// keeps the state, so the stale clock (state_since) keeps running; it
// records nudged_at, and needs-human follows stale_hours after the nudge.
func (t *txn) builderStale(it Item, stale time.Duration) {
	hours := t.cfg.Limits.StaleHours
	switch {
	case !it.NudgedAt.IsZero() && t.now.Sub(it.NudgedAt) > stale:
		t.move(it, StateNeedsHuman, fmt.Sprintf("stale: %s nudged %s more than %dh ago, still %s",
			it.Builder, it.NudgedAt.UTC().Format(time.RFC3339), hours, it.State), false)
	case !it.NudgedAt.IsZero():
		t.skip("waiting for %s: nudged at %s", it.Builder, it.NudgedAt.UTC().Format(time.RFC3339))
	case t.now.Sub(it.StateSince) > stale:
		reason := fmt.Sprintf("nudge: %s for more than %dh, waiting for %s", it.State, hours, it.Builder)
		t.res.Changes = append(t.res.Changes, Change{Item: it, To: it.State, EscalatedFrom: it.EscalatedFrom,
			PendingStage: it.PendingStage, Reason: reason, Nudge: true})
		t.effect(Effect{Kind: EffectNudge, Item: it.Key(), State: it.State, Text: it.Builder})
		t.skip("%s", reason)
	default:
		t.skip("waiting for %s", it.Builder)
	}
}

// --- escalation outside the table ---

// Escalate moves an item to needs-human for a reason the executor found
// rather than an input: an effect that kept failing, or facts chuck could
// not read for several ticks. It returns no change for an item already in
// needs-human or a terminal state, so a failure there cannot loop.
func Escalate(item Item, cfg *config.Loop, reason string) Result {
	if item.State == StateNeedsHuman || item.State.Terminal() {
		return noop(fmt.Sprintf("not escalated: already %s", item.State))
	}
	t := &txn{cfg: cfg, item: item}
	t.move(item, StateNeedsHuman, reason, false)
	return t.res
}

// Retargeted handles a base change observed during launch or merge,
// before GitHub delivers the edit. Apply the same rule as a webhook.
func Retargeted(item Item, cfg *config.Loop, reason string) Result {
	t := &txn{cfg: cfg, item: item}
	t.returnForHandoff(item, reason)
	return t.res
}

// MarkUnattributedPush distinguishes a push observed before its delivery
// from an ordinary human hold. Store the observation on the durable label
// effect, whether it came from a webhook, the tick or a merge recheck.
func (r *Result) MarkUnattributedPush(key Key, head string) {
	for i, ef := range r.Effects {
		if ef.Kind == EffectStateLabel && ef.State == StateNeedsHuman && ef.Item == key {
			r.Effects[i].SHA = head
		}
	}
}

// StateLabel is the loop:* label that mirrors a state on GitHub.
func StateLabel(s State) string { return "loop:" + string(s) }

// --- helpers ---

// is checks the item exists, has the kind (if given) and is in the state.
func (t *txn) is(item *Item, kind string, state State) bool {
	switch {
	case item == nil:
		t.skip("not in the loop")
	case kind != "" && item.Kind != kind:
		t.skip("not a loop %s", kind)
	case item.State != state:
		t.skip("item is %s, not %s", item.State, state)
	default:
		return true
	}
	return false
}

func short(sha string) string {
	if sha == "" {
		return "none"
	}
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func dedupe(xs []string) []string {
	var out []string
	for _, x := range xs {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// escalatedFromReady fixes the last change's escalated_from to ready. An
// item approved in this result is still awaiting-approval in the store,
// and a re-queue must not take back the approval it already has.
func (t *txn) escalatedFromReady() {
	t.res.Changes[len(t.res.Changes)-1].EscalatedFrom = StateReady
}
