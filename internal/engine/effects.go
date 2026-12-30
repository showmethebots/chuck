package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// Effect result statuses, as they appear in transitions.effects_json.
const (
	statusPending    = "pending"    // not run yet: committed, or after an earlier failure
	statusOK         = "ok"         // done
	statusFailed     = "failed"     // tried and failed; the tick retries it
	statusSkipped    = "skipped"    // nothing to do, or the part of chuck that does it is not built yet
	statusAbandoned  = "abandoned"  // will not be retried: unsafe now, or failed EscalateAfter ticks
	statusSuperseded = "superseded" // the item moved on before it ran
)

// effectRecord is one effect and what became of it.
type effectRecord struct {
	loop.Effect
	Result effectResult `json:"result"`
	// Withdrawal attempts both controls even on partial failure. Keep
	// successful steps across retries and superseding transitions.
	ApprovalID      int64 `json:"approval_id,omitempty"` // transition that granted the approval being withdrawn
	StatusWithdrawn bool  `json:"status_withdrawn,omitempty"`
	AutoMergeOff    bool  `json:"auto_merge_off,omitempty"`
}

type effectResult struct {
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
	// Ticks counts failed retries. At EscalateAfter withdrawals log and
	// continue; other failures escalate.
	Ticks int    `json:"ticks,omitempty"`
	At    string `json:"at,omitempty"`
}

func (r effectResult) open() bool { return r.Status == statusPending || r.Status == statusFailed }

func encodeRecords(rs []effectRecord) string {
	if len(rs) == 0 {
		return "[]"
	}
	b, err := json.Marshal(rs)
	if err != nil {
		// Every field is a string or a number.
		panic(err)
	}
	return string(b)
}

func decodeRecords(s string) ([]effectRecord, error) {
	var rs []effectRecord
	if err := json.Unmarshal([]byte(s), &rs); err != nil {
		return nil, err
	}
	return rs, nil
}

// outcome is what running an effect came to.
type outcome struct {
	status, detail string
	err            error
	escalate       string // non-empty: escalate the effect's item with this reason
	movedHead      string // merge check found a push before its signed delivery
	retargeted     bool
}

func (o outcome) result(at time.Time, prev effectResult) effectResult {
	r := effectResult{Status: o.status, Detail: o.detail, Ticks: prev.Ticks, At: at.Format(time.RFC3339)}
	if o.err != nil {
		r.Status, r.Error = statusFailed, o.err.Error()
	}
	return r
}

func ok(detail string) outcome      { return outcome{status: statusOK, detail: detail} }
func failed(err error) outcome      { return outcome{err: err} }
func skipped(detail string) outcome { return outcome{status: statusSkipped, detail: detail} }

// run performs one effect. Every effect is safe to run again: labels and
// statuses converge, a mention checks for its own marker, a launch checks
// for an open run, and a merge rechecks the PR first.
func (e *Engine) run(ctx context.Context, rc *repoCtx, rec *effectRecord, transitionID int64, idx int) outcome {
	ef := rec.Effect
	n := ef.Item.Number
	switch ef.Kind {
	case loop.EffectStateLabel:
		if err := syncLabel(ctx, rc.api, n, ef.State); err != nil {
			return failed(err)
		}
		return ok(loop.StateLabel(ef.State))
	case loop.EffectMention:
		return e.mention(ctx, rc, ef, transitionID, idx)
	case loop.EffectDisableAutoMerge:
		if err := disableAutoMerge(ctx, rc, n); err != nil {
			return failed(err)
		}
		return ok("auto-merge off")
	case loop.EffectWithdrawApproval:
		// One cleanup effect: neither control should wait for the other
		// to recover. An error from either blocks subsequent work.
		var statusErr, disableErr error
		if ef.SHA == "" {
			statusErr = errors.New("cannot withdraw approval: no approved SHA in transition history")
		} else if !rec.StatusWithdrawn {
			var gate *effectRecord
			if gate, statusErr = e.newerGate(ctx, rc.row.ID, rec); statusErr == nil {
				if gate != nil {
					// Another PR on this commit has its own gate: leave
					// the effective status as that gate's, even if an
					// older write of this commit's status landed last.
					statusErr = rc.api.SetStatus(ctx, ef.SHA, gate.Status, gate.Text, "")
				} else {
					statusErr = rc.api.SetStatus(ctx, ef.SHA, ef.Status, ef.Text, "")
				}
			}
			rec.StatusWithdrawn = statusErr == nil
		}
		if !rec.AutoMergeOff {
			disableErr = disableAutoMerge(ctx, rc, n)
			rec.AutoMergeOff = disableErr == nil
		}
		if err := errors.Join(statusErr, disableErr); err != nil {
			return failed(err)
		}
		return ok("auto-merge off; approval withdrawn at " + short(ef.SHA))
	case loop.EffectSetStatus:
		if ef.SHA == "" {
			return outcome{status: statusAbandoned, detail: "no sha to set chuck/loop on"}
		}
		if ef.Status == loop.StatusSuccess {
			if _, stop := e.mergeTarget(ctx, rc, ef); stop != nil {
				return *stop
			}
		}
		if err := rc.api.SetStatus(ctx, ef.SHA, ef.Status, ef.Text, ""); err != nil {
			return failed(err)
		}
		return ok(ef.Status + " on " + short(ef.SHA))
	case loop.EffectEnableAutoMerge:
		return e.merge(ctx, rc, ef)
	case loop.EffectDispatchWorkflow:
		if ef.SHA == "" {
			return outcome{status: statusAbandoned, detail: "no merge sha to deploy", escalate: "deploy-prod has no merge sha to deploy"}
		}
		if err := rc.api.DispatchWorkflow(ctx, ef.Workflow, rc.cfg.DefaultBranch, map[string]string{"sha": ef.SHA}); err != nil {
			return failed(err)
		}
		return ok(ef.Workflow + " for " + short(ef.SHA))
	case loop.EffectLaunch:
		it, err := e.Store.ItemByNumber(ctx, rc.row.ID, ef.Item.Kind, n)
		if err != nil {
			return failed(err)
		}
		if run, err := e.Store.OpenRun(ctx, it.ID); err == nil {
			return ok(fmt.Sprintf("run %d is already open", run.ID))
		} else if !errors.Is(err, memory.ErrNotFound) {
			return failed(err)
		}
		if e.Launcher == nil {
			return failed(errors.New("no worker launcher is configured"))
		}
		err = e.Launcher.Launch(ctx, LaunchRequest{Repo: rc.row, Config: rc.cfg, Item: it, Stage: ef.Stage,
			API: rc.api, ReviewHead: ef.SHA, ReviewBase: ef.BaseRef})
		var esc *Escalation
		if errors.As(err, &esc) {
			return outcome{status: statusAbandoned, detail: esc.Reason, escalate: esc.Reason, movedHead: esc.MovedHead, retargeted: esc.Retargeted}
		}
		if err != nil {
			return failed(err)
		}
		return ok("launched " + string(ef.Stage))
	case loop.EffectDestroyMachine:
		if e.Launcher == nil {
			return failed(errors.New("no worker launcher is configured"))
		}
		if err := e.Launcher.Destroy(ctx, ef.RunID); err != nil {
			return failed(err)
		}
		return ok(fmt.Sprintf("run %d destroyed", ef.RunID))
	case loop.EffectOpenRatchetIssue:
		it, err := e.Store.ItemByNumber(ctx, rc.row.ID, ef.Item.Kind, n)
		if err != nil {
			return failed(err)
		}
		detail, err := e.openRatchet(ctx, rc, it)
		if err != nil {
			return failed(err)
		}
		return ok(detail)
	case loop.EffectNudge:
		return e.nudgeBuilder(ctx, rc, ef, transitionID, idx)
	case loop.EffectConflict:
		return e.conflictComment(ctx, rc, ef, transitionID, idx)
	case loop.EffectBuilderLabel:
		// The label only shows the assignment; items.builder is the record.
		// Adding a label the issue already has is a no-op, so a retry is safe.
		if ef.Text == "" {
			return outcome{status: statusAbandoned, detail: "no builder to label"}
		}
		label := "builder:" + ef.Text
		if err := rc.api.AddLabel(ctx, n, label); err != nil {
			return failed(err)
		}
		return ok(label)
	case loop.EffectBuilderUnlabel:
		label := "builder:" + ef.Text
		if err := rc.api.RemoveLabel(ctx, n, label); err != nil {
			return failed(err)
		}
		return ok("removed " + label)
	case loop.EffectConvertToDraft:
		return e.toDraft(ctx, rc, ef)
	}
	return outcome{status: statusAbandoned, detail: "unknown effect " + string(ef.Kind)}
}

// syncLabel makes the item carry its state's loop:* label and no other
// state's. An approval label (loop:approve-merge, loop:approve-prod) stays
// only in the state it approves: once the item leaves that state the
// approval is spent or its head is gone, and a label left behind would
// read as approval of whatever comes next.
func syncLabel(ctx context.Context, api RepoAPI, number int, state loop.State) error {
	is, err := api.GetIssue(ctx, number)
	if err != nil {
		return err
	}
	want := loop.StateLabel(state)
	have := false
	for _, l := range is.Labels {
		if l.Name == want {
			have = true
			continue
		}
		if isStateLabel(l.Name) || staleApproval(l.Name, state) {
			if err := api.RemoveLabel(ctx, number, l.Name); err != nil {
				return err
			}
		}
	}
	if !have {
		return api.AddLabel(ctx, number, want)
	}
	return nil
}

func staleApproval(name string, state loop.State) bool {
	switch name {
	case loop.LabelApproveMerge:
		return state != loop.StateAwaitingMerge
	case loop.LabelApproveProd:
		return state != loop.StateAwaitingProdApproval
	}
	return false
}

func isStateLabel(name string) bool {
	return slices.ContainsFunc(loop.States, func(s loop.State) bool { return loop.StateLabel(s) == name })
}

// mention posts the comment that tells the humans an item needs them. Its
// marker names the transition and effect, so a retry finds the comment it
// already posted instead of posting twice. Only a comment by chuck's own
// bot counts: anyone can type a marker.
func (e *Engine) mention(ctx context.Context, rc *repoCtx, ef loop.Effect, transitionID int64, idx int) outcome {
	marker := fmt.Sprintf("transition=%d effect=%d", transitionID, idx)
	if posted, err := e.posted(ctx, rc, ef.Item.Number, marker); err != nil {
		return failed(err)
	} else if posted {
		return ok("already posted")
	}
	var at []string
	for _, h := range e.Humans {
		login, err := e.login(ctx, rc, h)
		if err != nil {
			return failed(fmt.Errorf("look up human %d: %w", h, err))
		}
		at = append(at, "@"+login)
	}
	body := fmt.Sprintf("%s this is now **%s**.\n\n%s", strings.Join(at, " "), ef.State, quote(ef.Text))
	if _, err := rc.api.Comment(ctx, ef.Item.Number, body, marker); err != nil {
		return failed(err)
	}
	return ok("posted")
}

// posted reports whether chuck's App already posted the comment carrying
// marker on issue or PR n, so a retried comment effect posts once.
func (e *Engine) posted(ctx context.Context, rc *repoCtx, n int, marker string) (bool, error) {
	cs, err := rc.api.IssueComments(ctx, n)
	if err != nil {
		return false, err
	}
	want := github.MarkerText(marker)
	for _, c := range cs {
		if c.User.ID == rc.bot && strings.Contains(c.Body, want) {
			return true, nil
		}
	}
	return false, nil
}

// nudgeBuilder posts chuck's one reminder to a quiet builder, on the issue before
// its handoff or on the PR after a review sent it back. It names the
// builder:<name> label rather than mentioning anyone: the builder reads
// its own label, and the humans hear only if it escalates. The name is
// config/chuck.yaml's, never text from GitHub.
func (e *Engine) nudgeBuilder(ctx context.Context, rc *repoCtx, ef loop.Effect, transitionID int64, idx int) outcome {
	if ef.Text == "" {
		return outcome{status: statusAbandoned, detail: "no builder to nudge"}
	}
	marker := fmt.Sprintf("transition=%d effect=%d", transitionID, idx)
	if posted, err := e.posted(ctx, rc, ef.Item.Number, marker); err != nil {
		return failed(err)
	} else if posted {
		return ok("already posted")
	}
	hours := 0
	if rc.cfg != nil {
		hours = rc.cfg.Limits.StaleHours
	}
	next := "open a pull request for it and mark it ready for review"
	if ef.State == loop.StateChangesRequested {
		next = "push fixes for the review's findings and mark this pull request ready for review"
	}
	body := fmt.Sprintf("`builder:%s` this has been **%s** for more than %dh. Please %s. "+
		"If nothing changes in another %dh, chuck hands it to a human.", ef.Text, ef.State, hours, next, hours)
	if _, err := rc.api.Comment(ctx, ef.Item.Number, body, marker); err != nil {
		return failed(err)
	}
	return ok("nudged " + ef.Text)
}

// conflictComment tells a builder its PR conflicts with its base and was
// sent back (#172). Like the nudge it names the builder:<name> label
// rather than mentioning anyone. Every word is fixed or chuck's own: the
// builder's name from config/chuck.yaml, the head as a short sha, and the
// base branch only when it is a plain branch name. GitHub's error text is
// never quoted.
func (e *Engine) conflictComment(ctx context.Context, rc *repoCtx, ef loop.Effect, transitionID int64, idx int) outcome {
	if ef.Text == "" {
		return outcome{status: statusAbandoned, detail: "no builder to tell"}
	}
	marker := fmt.Sprintf("transition=%d effect=%d", transitionID, idx)
	if posted, err := e.posted(ctx, rc, ef.Item.Number, marker); err != nil {
		return failed(err)
	} else if posted {
		return ok("already posted")
	}
	base := "the base branch"
	if b := loop.RefName(ef.BaseRef); b != loop.UnnamedRef {
		base = "`" + b + "`"
	}
	back := "chuck sent it back"
	if ef.State == loop.StateMerging {
		back = "chuck sent it back and withdrew its approval"
	}
	body := fmt.Sprintf("`builder:%s` this pull request conflicts with its base branch %s at `%s`, so it cannot merge. "+
		"%s. Merge %s into this branch, resolve the conflicts, push, "+
		"and mark the pull request ready for review again. The new head is reviewed again, and a risk path "+
		"needs a person's approval.", ef.Text, base, short(ef.SHA), back, base)
	if _, err := rc.api.Comment(ctx, ef.Item.Number, body, marker); err != nil {
		return failed(err)
	}
	return ok("told " + ef.Text + " of the conflict")
}

func (e *Engine) login(ctx context.Context, rc *repoCtx, id int64) (string, error) {
	if l, ok := e.logins[id]; ok {
		return l, nil
	}
	u, err := rc.api.UserByID(ctx, id)
	if err != nil {
		return "", err
	}
	if u.Login == "" || strings.ContainsAny(u.Login, " \n@") {
		return "", fmt.Errorf("user %d has login %q", id, u.Login)
	}
	e.logins[id] = u.Login
	return u.Login, nil
}

// quote renders a reason for a comment chuck posts as its App. Reasons
// can carry a worker's words (intake questions, review failures), so
// mentions are defused, the hidden-marker opener is escaped (a forged
// marker could make a later mention look already posted), and the length
// is capped.
func quote(s string) string {
	s = strings.ReplaceAll(s, "@", "@\u200b")
	s = strings.ReplaceAll(s, "<!--", "&lt;!--")
	if len(s) > 4000 {
		s = s[:4000] + "…"
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

func disableAutoMerge(ctx context.Context, rc *repoCtx, number int) error {
	pr, err := rc.api.PullRequest(ctx, number)
	if err != nil || pr.AutoMerge == nil || pr.State != "open" {
		return err
	}
	return rc.api.DisableAutoMerge(ctx, pr.NodeID)
}

// mergeTarget checks again immediately before both success and merge.
// Either effect can be retried after a push, retarget or config change.
func (e *Engine) mergeTarget(ctx context.Context, rc *repoCtx, ef loop.Effect) (github.PR, *outcome) {
	pr, err := rc.api.PullRequest(ctx, ef.Item.Number)
	switch {
	case err != nil:
		return pr, &outcome{err: err}
	case pr.Merged:
		return pr, &outcome{status: statusOK, detail: "already merged"}
	case pr.State != "open":
		return pr, &outcome{status: statusAbandoned, detail: "PR is closed"}
	case ef.SHA == "" || pr.Head.SHA != ef.SHA:
		reason := fmt.Sprintf("not merged: the head moved from %s to %s after the review cleared it", short(ef.SHA), short(pr.Head.SHA))
		return pr, &outcome{status: statusAbandoned, detail: reason, escalate: reason, movedHead: pr.Head.SHA}
	case pr.Draft:
		const reason = "not merged: PR is a draft; mark it ready before approval"
		return pr, &outcome{status: statusAbandoned, detail: reason, escalate: reason}
	case ef.BaseRef == "" || pr.Base.Ref != ef.BaseRef || pr.Base.Ref != rc.cfg.DefaultBranch:
		const reason = "not merged: the base changed or was not recorded at approval"
		return pr, &outcome{status: statusAbandoned, detail: reason, escalate: reason, retargeted: ef.BaseRef != "" && ef.BaseRef != pr.Base.Ref}
	}
	return pr, nil
}

func (e *Engine) merge(ctx context.Context, rc *repoCtx, ef loop.Effect) outcome {
	pr, stop := e.mergeTarget(ctx, rc, ef)
	if stop != nil {
		return *stop
	}
	merged, err := rc.api.AutoMerge(ctx, pr, ef.SHA, rc.cfg.MergeMethod)
	if err != nil {
		return failed(err)
	}
	if merged {
		return ok("merged " + short(ef.SHA))
	}
	return ok("auto-merge enabled at " + short(ef.SHA))
}

// toDraft converts a builder's PR back to a draft. It reads the PR first,
// so a retry of a PR already a draft, closed or merged changes nothing.
func (e *Engine) toDraft(ctx context.Context, rc *repoCtx, ef loop.Effect) outcome {
	pr, err := rc.api.PullRequest(ctx, ef.Item.Number)
	if err != nil {
		return failed(err)
	}
	switch {
	case pr.State != "open":
		return skipped("PR is not open")
	case pr.Draft:
		return ok("already a draft")
	case pr.NodeID == "":
		return outcome{status: statusAbandoned, detail: "PR has no node id", escalate: "could not convert the PR to a draft: no node id"}
	}
	if err := rc.api.ConvertToDraft(ctx, pr.NodeID); err != nil {
		return failed(err)
	}
	return ok("converted to draft")
}

// newerGate finds another PR's independently established gate on the same
// commit, if any: the status that PR's newest transition wrote
// successfully. A later transition alone isn't enough: its status write
// must have succeeded. Writes to one commit's status can land out of
// transition order (a retried success can overtake a later pending), so
// the withdrawal never trusts what is on GitHub: it writes that gate's own
// status again, which makes the effective status the newest gate's, not
// whichever write happened to land last. Calls run under the engine's
// single-writer lock.
func (e *Engine) newerGate(ctx context.Context, repoID int64, withdrawal *effectRecord) (*effectRecord, error) {
	items, err := e.Store.Items(ctx, repoID)
	if err != nil {
		return nil, err
	}
	var gate *effectRecord
	var gateID int64
	for _, it := range items {
		if it.Kind != memory.KindPR || it.Number == withdrawal.Item.Number ||
			(it.State != string(loop.StateAwaitingMerge) && it.State != string(loop.StateMerging)) {
			continue
		}
		tr, err := e.Store.LatestTransition(ctx, it.ID)
		if err != nil {
			return nil, err
		}
		if tr.ID <= withdrawal.ApprovalID || tr.ID <= gateID {
			continue
		}
		rs, err := decodeRecords(tr.Effects)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if r.Kind == loop.EffectSetStatus && r.SHA == withdrawal.SHA && r.Result.Status == statusOK &&
				(r.Status == loop.StatusPending || r.Status == loop.StatusSuccess) {
				r := r
				gate, gateID = &r, tr.ID
			}
		}
	}
	return gate, nil
}

// approvalTarget normally finds the approval on the current merging
// row. Before #73 a re-queue could return to merging with only a label;
// look back to the most recent actual approval in that case. A PR that
// waits in merging for its turn on dev (#193) has no approval yet: its
// target is the head and base its pending status names, which a push or
// retarget must still match and a withdrawal fails.
func (e *Engine) approvalTarget(ctx context.Context, id int64, latest []effectRecord) (loop.Effect, error) {
	if ef, ok := mergeTarget(latest); ok {
		return ef, nil
	}
	history, err := e.Store.Transitions(ctx, id)
	if err != nil {
		return loop.Effect{}, err
	}
	for i := len(history) - 2; i >= 0; i-- {
		if history[i].To != string(loop.StateMerging) {
			continue
		}
		rs, err := decodeRecords(history[i].Effects)
		if err != nil {
			return loop.Effect{}, err
		}
		if ef, ok := mergeTarget(rs); ok {
			return ef, nil
		}
	}
	return loop.Effect{}, nil // withdrawal still disables auto-merge and reports the missing SHA
}

// mergeTarget is a merging row's approval: its auto-merge, or else the
// pending status of a PR waiting for its turn on dev.
func mergeTarget(rs []effectRecord) (loop.Effect, bool) {
	for _, r := range rs {
		if r.Kind == loop.EffectEnableAutoMerge {
			return r.Effect, true
		}
	}
	for _, r := range rs {
		if r.Kind == loop.EffectSetStatus && r.Status == loop.StatusPending && r.SHA != "" {
			return r.Effect, true
		}
	}
	return loop.Effect{}, false
}

// reviewCleanup binds a withdrawal to the SHA of the previous merge
// effect, never the current PR head. Even an escalation without GitHub
// facts has that durable record. Carry unfinished cleanup to the new
// row: only the latest row is retried, and a second webhook can arrive
// before the first retry.
func (e *Engine) reviewCleanup(ctx context.Context, changes []loop.Change, effects []loop.Effect) ([]effectRecord, error) {
	var pending []effectRecord
	approvalIDs := map[loop.Key]int64{}
	for _, c := range changes {
		if c.Item.Kind != loop.KindPR || c.Item.ID == 0 {
			continue
		}
		tr, err := e.Store.LatestTransition(ctx, c.Item.ID)
		if err != nil {
			return nil, err
		}
		rs, err := decodeRecords(tr.Effects)
		if err != nil {
			return nil, err
		}
		for i, ef := range effects {
			if ef.Item == c.Item.Key() && ef.Kind == loop.EffectWithdrawApproval {
				target, err := e.approvalTarget(ctx, c.Item.ID, rs)
				if err != nil {
					return nil, err
				}
				effects[i].SHA = target.SHA
				approvalIDs[ef.Item] = tr.ID
			}
		}
		for _, r := range rs {
			switch r.Kind {
			case loop.EffectWithdrawApproval, loop.EffectDisableAutoMerge, loop.EffectDestroyMachine:
				if r.Result.open() && !slices.Contains(effects, r.Effect) {
					pending = append(pending, r)
				}
			}
		}
	}
	for _, ef := range effects {
		rec := effectRecord{Effect: ef, Result: effectResult{Status: statusPending}}
		if ef.Kind == loop.EffectWithdrawApproval {
			rec.ApprovalID = approvalIDs[ef.Item]
		}
		pending = append(pending, rec)
	}
	return pending, nil
}

// supersede marks a transition's unfinished effects superseded: its item
// has a newer row, and only the newest row's effects are retried.
func (e *Engine) supersede(ctx context.Context, transitionID int64) {
	t, err := e.transitionByID(ctx, transitionID)
	if err != nil {
		return
	}
	rs, err := decodeRecords(t.Effects)
	if err != nil {
		return
	}
	changed := false
	for i := range rs {
		if rs[i].Result.open() {
			rs[i].Result.Status, changed = statusSuperseded, true
		}
	}
	if changed {
		if err := e.Store.RecordEffects(ctx, transitionID, encodeRecords(rs)); err != nil {
			e.Log.Error("supersede effects", "transition", transitionID, "err", err.Error())
		}
	}
}

func (e *Engine) transitionByID(ctx context.Context, id int64) (memory.Transition, error) {
	return e.Store.TransitionByID(ctx, id)
}

// retryEffects runs an item's newest row's unfinished effects again, in
// order, stopping at the first that still fails. One that has failed
// EscalateAfter ticks is abandoned and the item escalates, except that
// approval withdrawal logs the failure and keeps retrying even after close.
func (e *Engine) retryEffects(ctx context.Context, rc *repoCtx, it memory.Item) {
	t, err := e.Store.LatestTransition(ctx, it.ID)
	if err != nil {
		return
	}
	rs, err := decodeRecords(t.Effects)
	if err != nil {
		e.Log.Error("decode effects", "transition", t.ID, "err", err.Error())
		return
	}
	now := e.now()
	for i := range rs {
		if !rs[i].Result.open() {
			continue
		}
		prev := rs[i].Result
		o := e.run(ctx, rc, &rs[i], t.ID, i)
		rs[i].Result = o.result(now, prev)
		escalate := o.escalate
		if rs[i].Result.Status == statusFailed {
			rs[i].Result.Ticks++
			if rs[i].Kind == loop.EffectWithdrawApproval {
				// A green status can be reused even after the PR closes.
				// Never abandon revocation or rely on escalating a terminal item.
				if rs[i].Result.Ticks == EscalateAfter {
					e.Log.Error("approval withdrawal still failing; will keep retrying", "item", it.ID, "sha", rs[i].SHA, "err", rs[i].Result.Error)
				}
			} else if rs[i].Result.Ticks >= EscalateAfter {
				rs[i].Result.Status = statusAbandoned
				escalate = fmt.Sprintf("%s failed %d ticks running: %s", rs[i].Kind, rs[i].Result.Ticks, rs[i].Result.Error)
			}
		}
		if err := e.Store.RecordEffects(ctx, t.ID, encodeRecords(rs)); err != nil {
			e.Log.Error("record effect", "transition", t.ID, "err", err.Error())
			return
		}
		if escalate != "" {
			e.escalateKey(ctx, rc, rs[i].Item, escalate, o.movedHead, o.retargeted)
			return
		}
		if rs[i].Result.Status == statusFailed {
			return
		}
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	if sha == "" {
		return "none"
	}
	return sha
}
