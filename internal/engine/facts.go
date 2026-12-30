package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// failedConclusions are the check-run conclusions that fail a build.
var failedConclusions = map[string]bool{
	"failure": true, "timed_out": true, "cancelled": true, "action_required": true, "startup_failure": true,
}

// storeFacts is what the store alone knows: WIP, the ready queue, and for
// an item its attempts, open run and linked item.
func (e *Engine) storeFacts(ctx context.Context, rc *repoCtx, item *memory.Item) (loop.Facts, []memory.Item, error) {
	var f loop.Facts
	items, err := e.Store.Items(ctx, rc.row.ID)
	if err != nil {
		return f, nil, err
	}
	for i := range items {
		it := &items[i]
		s := loop.State(it.State)
		if s.HoldsSlot() {
			f.ActiveCount++
			if it.Builder != "" {
				if f.BuilderActive == nil {
					f.BuilderActive = map[string]int{}
				}
				f.BuilderActive[it.Builder]++
			}
		}
		if s == loop.StateReady {
			f.Ready = append(f.Ready, *toLoop(it))
		}
	}
	if f.OnDev, err = e.onDev(ctx, items, item); err != nil {
		return f, nil, err
	}
	// Read only when an assignment could follow. The builders' permissions
	// come after doctor passes: a repo it holds assigns no one, and a
	// refusal read while it is held would outlive the fix in the cache.
	if e.mayAssign(rc, items, item, f.ActiveCount) {
		if f.Doctor = e.doctorResult(ctx, rc, false); f.Doctor != nil && len(f.Doctor.Misses) == 0 {
			f.BuilderPermissions = e.builderPermissions(ctx, rc)
			for i := range items {
				if it := &items[i]; mayTurnReady(it, item) {
					e.readDepends(ctx, rc, &f, it.Number, it.Criteria)
				}
			}
		}
	}
	if item == nil {
		return f, items, nil
	}
	f.Attempts = map[config.Stage]int{}
	for _, st := range config.Stages {
		n, err := e.Store.Attempts(ctx, item.ID, string(st))
		if err != nil {
			return f, nil, err
		}
		f.Attempts[st] = n
	}
	switch run, err := e.Store.OpenRun(ctx, item.ID); {
	case err == nil:
		f.OpenRun = &loop.OpenRun{ID: run.ID, Stage: config.Stage(run.Stage), Attempt: run.Attempt, BaseRef: run.BaseRef}
	case !errors.Is(err, memory.ErrNotFound):
		return f, nil, err
	}
	f.Linked = linked(items, item)
	return f, items, nil
}

// cameFromApproval says whether an item in merging got there by a human's
// approval in awaiting-merge, rather than by a clean review (#193).
func (e *Engine) cameFromApproval(ctx context.Context, id int64) (bool, error) {
	history, err := e.Store.Transitions(ctx, id)
	if err != nil {
		return false, err
	}
	for i := len(history) - 1; i >= 0; i-- {
		if h := history[i]; h.To == string(loop.StateMerging) && h.From != string(loop.StateMerging) {
			return h.From == string(loop.StateAwaitingMerge), nil
		}
	}
	return false, nil
}

// onDev lists, lowest first, the repo's PRs other than item that hold
// dev (#193): one deployed to it, checked there or promoted, or one in
// merging whose head chuck approved, which GitHub may merge at any time.
// A PR still waiting in merging for its turn holds nothing.
func (e *Engine) onDev(ctx context.Context, items []memory.Item, item *memory.Item) ([]int, error) {
	var nums []int
	for i := range items {
		it := &items[i]
		if it.Kind != memory.KindPR || (item != nil && it.ID == item.ID) {
			continue
		}
		switch s := loop.State(it.State); {
		case s.OnDev():
			nums = append(nums, it.Number)
		case s == loop.StateMerging:
			tr, err := e.Store.LatestTransition(ctx, it.ID)
			if err != nil {
				return nil, err
			}
			rs, err := decodeRecords(tr.Effects)
			if err != nil {
				return nil, err
			}
			target, err := e.approvalTarget(ctx, it.ID, rs)
			if err != nil {
				return nil, err
			}
			if target.Kind != loop.EffectSetStatus {
				nums = append(nums, it.Number) // approved, or a record chuck cannot read: assume approved
			}
		}
	}
	slices.Sort(nums)
	return nums, nil
}

// mayAssign says whether this input could give an issue a builder: the
// repo names one, a WIP slot is free or the input's own item could free
// one, and an issue is ready or unstaffed, or the input's own item is
// awaiting approval or escalated (an approval or re-queue makes it ready).
// Were it ever wrong, nothing would be assigned until the next tick.
func (e *Engine) mayAssign(rc *repoCtx, items []memory.Item, item *memory.Item, active int) bool {
	if rc.cfg == nil || len(rc.cfg.Builders) == 0 {
		return false
	}
	if active >= rc.cfg.WIPLimit && (item == nil || !loop.State(item.State).HoldsSlot()) {
		return false
	}
	if item != nil {
		switch loop.State(item.State) {
		case loop.StateAwaitingApproval, loop.StateNeedsHuman:
			return true
		}
	}
	for i := range items {
		switch loop.State(items[i].State) {
		case loop.StateReady, loop.StateUnstaffed:
			return true
		}
	}
	return false
}

// mayTurnReady says whether an input for item could assign it: it is ready,
// or this input could make it so. An issue being approved is read from the
// body the approval is for, not here.
func mayTurnReady(it, item *memory.Item) bool {
	switch loop.State(it.State) {
	case loop.StateReady, loop.StateUnstaffed:
		return true
	case loop.StateNeedsHuman:
		return item != nil && it.ID == item.ID
	}
	return false
}

// dependsTime is what one input, or one tick of a repo, may spend on
// reading what issues depend on. The engine holds its lock meanwhile; what
// is unread by then counts as open.
const dependsTime = 20 * time.Second

// readDepends adds to f which of the issues that number's body names are
// closed, or are a plan it is itself part of (#176), up to the first that is
// neither: one is enough to hold it.
func (e *Engine) readDepends(ctx context.Context, rc *repoCtx, f *loop.Facts, number int, body string) {
	needs := loop.DependsOn(rc.loop.FullName, number, body).Issues
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, dependsTime-rc.dependsSpent)
	defer func() { cancel(); rc.dependsSpent += time.Since(start) }()
	for _, n := range needs {
		is, seen := rc.needed[n]
		if !seen && ctx.Err() == nil {
			var err error
			if is, err = rc.api.GetIssue(ctx, n); err != nil {
				e.unread(rc, n, err)
				is = github.Issue{Number: n}
			}
			if rc.needed == nil {
				rc.needed = map[int]github.Issue{}
			}
			rc.needed[n] = is
		}
		switch e.standing(ctx, rc, is, number, map[int]bool{}) {
		case isOpen:
			return
		case isClosed:
			if !slices.Contains(f.DependsClosed, n) {
				f.DependsClosed = append(f.DependsClosed, n)
			}
		case isOwnPlan:
			f.OwnPlans = append(f.OwnPlans, loop.OwnPlan{Issue: number, Plan: n})
		}
	}
}

func (e *Engine) unread(rc *repoCtx, n int, err error) {
	e.Log.Warn("read an issue another depends on", "repo", rc.loop.FullName, "issue", n, "err", err.Error())
}

// standing is how an issue stands for one that depends on it.
type standing int

const (
	isOpen    standing = iota // or was not read: a later tick reads it again
	isClosed                  // on GitHub; or a plan, and every part of it is
	isOwnPlan                 // a plan the asking issue is part of, which cannot end before it
)

// standing says how is stands for issue self. A merge that says "Closes #N"
// closes N, but chuck leaves a plan open when its approach is approved
// (#113), so its parts say whether it is done.
func (e *Engine) standing(ctx context.Context, rc *repoCtx, is github.Issue, self int, asked map[int]bool) standing {
	if is.State == "closed" {
		return isClosed
	}
	if is.State == "" || asked[is.Number] { // a plan inside itself is asked about once
		return isOpen
	}
	asked[is.Number] = true
	pl, seen := rc.plans[is.Number]
	if !seen {
		var err error
		if pl, err = e.planOf(ctx, rc, is); err != nil {
			e.unread(rc, is.Number, err)
		}
		if rc.plans == nil {
			rc.plans = map[int]plan{}
		}
		rc.plans[is.Number] = pl
	}
	out := isOpen
	if pl.approved && len(pl.parts) > 0 {
		out = isClosed
	}
	for _, p := range pl.parts {
		ours := strings.HasSuffix(strings.ToLower(p.RepositoryURL), "/repos/"+strings.ToLower(rc.loop.FullName))
		switch {
		case ours && p.Number == self:
			return isOwnPlan
		case p.State == "closed":
		case !ours:
			out = isOpen
		default:
			switch e.standing(ctx, rc, p, self, asked) {
			case isOwnPlan:
				return isOwnPlan
			case isOpen:
				out = isOpen
			}
		}
	}
	return out
}

// plan is what an open issue with no work of its own was split into, and
// whether its approach was approved.
type plan struct {
	parts    []github.Issue
	approved bool
}

func (e *Engine) planOf(ctx context.Context, rc *repoCtx, is github.Issue) (plan, error) {
	if len(loop.IssueCriteria(is.Body)) > 0 {
		return plan{}, nil
	}
	it, err := e.Store.ItemByNumber(ctx, rc.row.ID, memory.KindIssue, is.Number)
	if err != nil && !errors.Is(err, memory.ErrNotFound) {
		return plan{}, err
	}
	parts, perr := rc.api.SubIssues(ctx, is.Number)
	return plan{parts: parts, approved: err == nil && loop.State(it.State) == loop.StateClosed}, perr
}

// subIssues are the numbers of an issue's sub-issues.
func subIssues(ctx context.Context, rc *repoCtx, n int) ([]int, error) {
	subs, err := rc.api.SubIssues(ctx, n)
	if err != nil {
		return nil, err
	}
	ns := make([]int, 0, len(subs))
	for _, is := range subs {
		ns = append(ns, is.Number)
	}
	return ns, nil
}

// linked is the issue a PR serves, or the newest PR an issue follows.
func linked(items []memory.Item, item *memory.Item) *loop.Item {
	var best *memory.Item
	for i := range items {
		it := &items[i]
		switch {
		case item.Kind == memory.KindPR && it.Kind == memory.KindIssue && it.Number == item.IssueNumber:
			return toLoop(it)
		case item.Kind == memory.KindIssue && it.Kind == memory.KindPR && it.IssueNumber == item.Number:
			if best == nil || it.ID > best.ID {
				best = it
			}
		}
	}
	return toLoop(best)
}

// facts is everything Transition needs for an input on an item: the store
// facts plus what GitHub says now. It reads only what the item's state and
// the input can use.
func (e *Engine) facts(ctx context.Context, rc *repoCtx, item *memory.Item, in loop.Input) (loop.Facts, error) {
	f, items, err := e.storeFacts(ctx, rc, item)
	if err != nil {
		return f, err
	}
	if item == nil {
		if w := in.Webhook; w != nil && w.Event == "pull_request" && (w.Action == "opened" || w.Action == "ready_for_review") {
			return f, e.handoffFacts(ctx, rc, items, w.Number, w.SenderID, &f)
		}
		return f, nil
	}
	state := loop.State(item.State)

	if item.Kind == memory.KindIssue {
		if state == loop.StateIntake {
			is, err := rc.api.GetIssue(ctx, item.Number)
			if err != nil {
				return f, err
			}
			f.IssueCriteria = loop.IssueCriteria(is.Body)
			f.Supersedes = loop.SupersedesTargets(is.Body)
			// The suite's test names are not read yet: SuiteTests stays
			// empty, so any Supersedes line fails closed to needs-human
			// until something reads the suite (not built).
			if f.SubIssues, err = subIssues(ctx, rc, item.Number); err != nil {
				return f, err
			}
			for _, it := range items {
				if it.Kind == memory.KindIssue && containsInt(f.SubIssues, it.Number) {
					f.SubIssuesKnown = append(f.SubIssuesKnown, it.Number)
				}
			}
		}
		if state == loop.StateAwaitingApproval {
			// The body the approval is for: the labeled delivery's own,
			// or what the dashboard press reads now.
			switch w, d := in.Webhook, in.Action; {
			case w != nil && w.Event == "issues" && w.Action == "labeled" && w.Label == loop.LabelReady:
				f.ApprovalBody = &w.Body
			case d != nil && (d.Action == loop.ActionApprove || d.Action == loop.ActionCloseApproach):
				is, err := rc.api.GetIssue(ctx, item.Number)
				if err != nil {
					return f, err
				}
				f.ApprovalBody = &is.Body
			}
			// A parent with no criteria of its own is never approved (#113).
			if f.ApprovalBody != nil {
				if f.SubIssues, err = subIssues(ctx, rc, item.Number); err != nil {
					return f, err
				}
				if f.BuilderPermissions != nil { // it may be assigned at once
					e.readDepends(ctx, rc, &f, item.Number, *f.ApprovalBody)
				}
			}
		}
		return f, nil
	}

	// A PR.
	if f.PR, err = e.prFacts(ctx, rc, item.Number, item.IssueNumber); err != nil {
		return f, err
	}
	switch run, err := e.Store.LatestVerdict(ctx, item.ID, string(config.StageReview)); {
	case err == nil:
		rv, perr := loop.ParseVerdict(config.StageReview, []byte(run.VerdictJSON))
		if perr != nil {
			return f, fmt.Errorf("stored review verdict: %w", perr)
		}
		f.ReviewedSHA, f.ReviewedBase = rv.Review.ReviewedSHA, run.BaseRef
	case !errors.Is(err, memory.ErrNotFound):
		return f, err
	}
	if state == loop.StateMerging {
		if f.WaitApproved, err = e.cameFromApproval(ctx, item.ID); err != nil {
			return f, err
		}
	}
	if state == loop.StateReview || state == loop.StateNeedsHuman {
		tr, err := e.Store.LatestTransition(ctx, item.ID)
		if err != nil {
			return f, err
		}
		rs, err := decodeRecords(tr.Effects)
		if err != nil {
			return f, err
		}
		for _, r := range rs {
			if r.Kind == loop.EffectStateLabel && r.State == loop.StateNeedsHuman {
				f.UnattributedHead, f.DeferredPusher = r.SHA, r.DeferredPusher
				break
			}
			if (r.Kind == loop.EffectStateLabel || r.Kind == loop.EffectLaunch) && r.SHA != "" {
				f.ReviewHead, f.ReviewBase = r.SHA, r.BaseRef
				break
			}
		}
	}
	if v := in.Verdict; v != nil && v.Verdict != nil && v.Verdict.Review != nil && v.Verdict.Review.Outcome == "posted" {
		if f.ReviewSaysClean, err = e.reviewSaysClean(ctx, rc, item.Number, v.Verdict.Review); err != nil {
			return f, err
		}
	}
	if state == loop.StateValidating && item.IssueNumber > 0 {
		body, err := e.criteriaBody(ctx, rc, item.IssueNumber)
		if err != nil {
			return f, err
		}
		f.IssueCriteria = loop.IssueCriteria(body)
	}
	return f, nil
}

// criteriaBody is the text an issue's criteria are read from: the body as
// approved, or the live issue for one with no recorded approval.
func (e *Engine) criteriaBody(ctx context.Context, rc *repoCtx, number int) (string, error) {
	it, err := e.Store.ItemByNumber(ctx, rc.row.ID, memory.KindIssue, number)
	switch {
	case err == nil && it.Approved:
		return it.Criteria, nil
	case err != nil && !errors.Is(err, memory.ErrNotFound):
		return "", err
	}
	is, err := rc.api.GetIssue(ctx, number)
	return is.Body, err
}

// handoffFacts reads a PR not yet in the loop for a handoff: which loop
// issues its body closes, and, when that is exactly one, the issue as
// Linked and the PR as GitHub has it now. The body only names the claim;
// Transition decides from ids and chuck's record whether it counts.
func (e *Engine) handoffFacts(ctx context.Context, rc *repoCtx, items []memory.Item, number int, sender int64, f *loop.Facts) error {
	if number <= 0 {
		return nil
	}
	pr, err := rc.api.PullRequest(ctx, number)
	if err != nil {
		return err
	}
	var claimed *memory.Item
	for _, n := range loop.ClosedIssues(pr.Body) {
		for i := range items {
			if it := &items[i]; it.Kind == memory.KindIssue && it.Number == n {
				f.Claims = append(f.Claims, n)
				claimed = it
			}
		}
	}
	if len(f.Claims) == 0 {
		return e.selfStartFacts(ctx, rc, pr, sender, f)
	}
	if len(f.Claims) != 1 {
		return nil
	}
	f.Linked = toLoop(claimed)
	f.PR, err = e.prFactsOf(ctx, rc, pr, claimed.Number)
	return err
}

// prFacts reads a PR as GitHub has it now.
func (e *Engine) prFacts(ctx context.Context, rc *repoCtx, number, issue int) (*loop.PRFacts, error) {
	pr, err := rc.api.PullRequest(ctx, number)
	if err != nil {
		return nil, err
	}
	return e.prFactsOf(ctx, rc, pr, issue)
}

// prFactsOf completes the facts of a PR already read.
func (e *Engine) prFactsOf(ctx context.Context, rc *repoCtx, pr github.PR, issue int) (*loop.PRFacts, error) {
	number := pr.Number
	p := &loop.PRFacts{
		Number: pr.Number, Open: pr.State == "open", Merged: pr.Merged, Draft: pr.Draft,
		HeadSHA: pr.Head.SHA, HeadRef: pr.Head.Ref, BaseRef: pr.Base.Ref, MergeSHA: pr.MergeSHA, AuthorID: pr.User.ID,
		ClosesIssue: issue > 0 && loop.ClosesIssue(pr.Body, issue),
		Conflict:    pr.Conflicted(),
		SameRepo: pr.Head.Repo != nil && pr.Base.Repo != nil && pr.Head.Repo.ID > 0 &&
			pr.Head.Repo.ID == pr.Base.Repo.ID,
	}
	if !pr.Merged {
		p.MergeSHA = ""
	}
	files, err := rc.api.PRFiles(ctx, number)
	switch {
	case errors.Is(err, github.ErrTooManyFiles):
		// A partial list cannot clear a PR; it fails closed as a risk path.
		p.TooManyFiles = true
	case err != nil:
		return nil, err
	}
	for _, fl := range files {
		p.ChangedFiles = append(p.ChangedFiles, fl.Name)
		if fl.PreviousName != "" {
			p.PreviousNames = append(p.PreviousNames, fl.PreviousName)
		}
	}
	if p.HeadSHA == "" {
		return p, nil
	}
	// Check runs are listed by commit, so a fork PR at the same sha adds its
	// runs too and can fail a loop PR's build. That fails closed: the item
	// goes to a human, never to merge.
	runs, err := rc.api.CheckRuns(ctx, p.HeadSHA)
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		if r.Status == "completed" && failedConclusions[r.Conclusion] {
			p.ChecksFailed = true
		}
	}
	statuses, err := rc.api.Statuses(ctx, p.HeadSHA)
	if err != nil {
		return nil, err
	}
	loopSeen, latest := false, map[string]bool{}
	for _, s := range statuses { // newest first; each context's first is its current state
		if s.Context == github.StatusContext {
			// Only chuck's App may speak for chuck/loop. A status anyone
			// else set under that name is ignored, not trusted.
			if !loopSeen && s.Creator.ID == rc.bot {
				p.LoopStatus, loopSeen = s.State, true
			}
			continue
		}
		if latest[s.Context] {
			continue
		}
		latest[s.Context] = true
		if s.State == "failure" || s.State == "error" {
			p.ChecksFailed = true
		}
	}
	return p, nil
}

// reviewSaysClean reports whether a review's own comment says its head is
// clean: chuck's App posted it on this PR at the verdict's comment_url, its
// body still hashes to comment_sha256, and it opens with pr-review's one
// clean shape, "### PR review" then "No issues found at <reviewed_sha>". A
// review that withheld findings at a stop condition, or posted nothing,
// says no such thing, so the PR waits for a human (loop.holds).
func (e *Engine) reviewSaysClean(ctx context.Context, rc *repoCtx, number int, v *loop.ReviewVerdict) (bool, error) {
	if v.CommentURL == "" || v.CommentSHA256 == "" || v.ReviewedSHA == "" {
		return false, nil
	}
	cs, err := rc.api.IssueComments(ctx, number)
	if err != nil {
		return false, err
	}
	for _, c := range cs {
		if c.HTMLURL != v.CommentURL {
			continue
		}
		sum := sha256.Sum256([]byte(c.Body))
		return c.User.ID == rc.bot && hex.EncodeToString(sum[:]) == v.CommentSHA256 &&
			cleanReviewBody(c.Body, v.ReviewedSHA), nil
	}
	return false, nil
}

// cleanReviewBody is pr-review's clean report for sha: the heading, then a
// first line naming that exact head and no findings.
func cleanReviewBody(body, sha string) bool {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if len(lines) < 3 || lines[0] != "### PR review" || lines[1] != "" {
		return false
	}
	rest, ok := strings.CutPrefix(lines[2], "No issues found at "+sha)
	return ok && (rest == "" || rest[0] == '.' || rest[0] == ' ')
}

func containsInt(xs []int, x int) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// selfStartFacts reads a PR that claims no loop issue for a self_start
// builder's handoff (#89): when its body closes exactly one issue, and
// that issue is open, really an issue and has no loop item (the caller
// has already seen no claim), the issue becomes SelfStartIssue and the PR
// is read as GitHub has it now. Anyone else's PR, or a PR closing none or
// several issues, costs no read.
func (e *Engine) selfStartFacts(ctx context.Context, rc *repoCtx, pr github.PR, sender int64, f *loop.Facts) error {
	selfStarter := false
	for _, b := range rc.loop.Builders {
		if rc.cfg != nil && sender > 0 && b.BotID == sender && b.SelfStart && slices.Contains(rc.cfg.Builders, b.Name) {
			selfStarter = true
		}
	}
	closed := loop.ClosedIssues(pr.Body)
	if !selfStarter || len(closed) != 1 {
		return nil
	}
	is, err := rc.api.GetIssue(ctx, closed[0])
	switch {
	case github.IsStatus(err, http.StatusNotFound):
		return nil
	case err != nil:
		return err
	case is.State != "open" || is.PullRequest != nil:
		return nil
	}
	p, err := e.prFactsOf(ctx, rc, pr, closed[0])
	if err != nil {
		return err
	}
	f.SelfStartIssue, f.PR, f.IssueCriteria = closed[0], p, loop.IssueCriteria(is.Body)
	f.BuilderPermissions = e.builderPermissions(ctx, rc)
	return nil
}
