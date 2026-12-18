package engine

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

func TestHandoffBindsRevision(t *testing.T) {
	body := prEvent(13, tinkerBot, false)
	for _, action := range []string{"ready_for_review", "opened"} {
		t.Run(action, func(t *testing.T) {
			fx, pr := handoffFixture(t)
			pr.Head.SHA = newHead
			fx.deliver("pull_request", action, body)
			fx.deliver("pull_request", "ready_for_review", strings.Replace(strings.Replace(body, head, newHead, 1), `"main"`, `"other"`, 1))
			if fx.state("issue", 12) != "building" || len(fx.lnch.launched) != 0 {
				t.Fatal("stale handoff accepted")
			}
			fresh := strings.Replace(body, head, newHead, 1)
			fx.deliver("pull_request", "ready_for_review", fresh)
			fx.deliver("pull_request", "synchronize", fresh)
			fx.deliver("pull_request", "edited", fresh+`,"changes":{"base":{"ref":{"from":"other"}}}`)
			if fx.state("pr", 13) != "review" || len(fx.lnch.launched) != 1 || len(fx.lnch.destroyed) != 0 {
				t.Fatal("late delivery invalidated a matching handoff")
			}
		})
	}
}

func TestVerdictCannotSubstituteNewHead(t *testing.T) {
	fx, pr := handoffFixture(t)
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	run := openRun(t, fx, fx.item("pr", 13).ID, "review")
	// A push reaches the worker and GitHub before synchronize reaches chuck.
	pr.Head.SHA = newHead
	v := cleanReview()
	v.Review.ReviewedSHA = newHead
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, memory.RunEnd{Status: "finished"}); err != nil {
		t.Fatal(err)
	}
	if fx.state("pr", 13) != "changes-requested" || !pr.Draft || len(fx.gh.setStatus) != 0 {
		t.Fatal("verdict cleared a head not handed off")
	}
}

func TestFailedReviewAfterPush(t *testing.T) {
	fx, pr := handoffFixture(t)
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	run := openRun(t, fx, fx.item("pr", 13).ID, "review")
	pr.Head.SHA = newHead
	v := &loop.Verdict{Review: &loop.ReviewVerdict{Outcome: "failed", Summary: "head changed"}}
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, memory.RunEnd{Status: "finished"}); err != nil {
		t.Fatal(err)
	}
	if !pr.Draft || fx.state("pr", 13) != "changes-requested" {
		t.Fatal("failed review masked revision drift")
	}
}

func TestManualReviewKeepsHandoff(t *testing.T) {
	for _, moved := range []bool{false, true} {
		fx, pr := handoffFixture(t)
		fx.gh.loopSHA = "manual"
		fx.gh.loopJSON = strings.Replace(fx.gh.loopJSON, `"auto_advance": true`, `"auto_advance": false`, 1)
		body := prEvent(13, tinkerBot, false)
		fx.deliver("pull_request", "ready_for_review", body)
		if len(fx.lnch.launched) != 0 {
			t.Fatal("expected manual launch")
		}
		if moved {
			pr.Head.SHA = newHead
		}
		if _, err := fx.e.Act(fx.ctx, fx.repo.ID, "pr", 13, loop.DashboardInput{Action: loop.ActionRunStage, Stage: "review", Actor: "human", ActorID: human}); err != nil {
			t.Fatal(err)
		}
		fx.deliver("pull_request", "synchronize", strings.Replace(body, head, pr.Head.SHA, 1))
		if moved {
			if len(fx.lnch.launched) != 0 || fx.state("pr", 13) != "changes-requested" {
				t.Fatal("manual run accepted a new head")
			}
		} else if len(fx.lnch.launched) != 1 || fx.state("pr", 13) != "review" {
			t.Fatal("manual run lost the original handoff")
		}
	}
}

func TestWithdrawalRetriesOnlyUnfinishedControl(t *testing.T) {
	fx, pr := approvedFixture(t)
	fx.gh.setFail("DisableAutoMerge", errBoom)
	pr.Head.SHA = newHead
	fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, newHead, 1))
	fx.tick()
	if pr.AutoMerge == nil || fx.gh.count("DisableAutoMerge") != 2 {
		t.Fatal("did not retry disable")
	}
	// A new transition must preserve the successful status write, too.
	fx.gh.setFail("DisableAutoMerge", nil)
	fx.deliver("pull_request", "closed", prEvent(13, tinkerBot, false))
	if pr.AutoMerge != nil || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure"}) {
		t.Fatalf("auto-merge %v, statuses %v", pr.AutoMerge, fx.gh.setStatus)
	}
}

func TestLateBuilderPushAndReviewClose(t *testing.T) {
	for _, merged := range []bool{false, true} {
		fx, _ := handoffFixture(t)
		body := prEvent(13, tinkerBot, false)
		fx.deliver("pull_request", "ready_for_review", body)
		run := openRun(t, fx, fx.item("pr", 13).ID, "review")
		fx.deliver("pull_request", "synchronize", body)
		fx.deliver("pull_request", "synchronize", prEvent(13, human, true))
		if fx.state("pr", 13) != "review" || len(fx.lnch.destroyed) != 0 {
			t.Fatal("late push cancelled fresh review")
		}
		if merged {
			body = strings.Replace(body, `"draft":false`, `"draft":false,"merged":true`, 1)
		}
		fx.deliver("pull_request", "closed", body)
		if r, err := fx.store.RunByID(fx.ctx, run.ID); err != nil || r.Status != memory.RunCancelled || !slices.Equal(fx.lnch.destroyed, []int64{run.ID}) {
			t.Fatalf("close merged=%v: run=%s err=%v destroyed=%v", merged, r.Status, err, fx.lnch.destroyed)
		}
	}
}

func TestRepeatRequeueReopensTheGate(t *testing.T) {
	fx, _ := approvedFixture(t)
	fx.now = fx.now.Add(48 * time.Hour)
	fx.tick()
	requeue := func() {
		if _, err := fx.e.Act(fx.ctx, fx.repo.ID, "pr", 13, loop.DashboardInput{Action: loop.ActionRequeue, Actor: "human", ActorID: human}); err != nil {
			t.Fatal(err)
		}
	}
	fx.gh.setFail("SetStatus", errBoom)
	requeue()
	for i := 0; i < EscalateAfter; i++ {
		fx.tick()
	}
	if fx.state("pr", 13) != "needs-human" {
		t.Fatal("failed pending did not escalate")
	}
	fx.gh.setFail("SetStatus", nil)
	requeue()
	if !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure", head + " pending"}) {
		t.Fatalf("statuses %v", fx.gh.setStatus)
	}
}

func TestReviewInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name, action, changes string
		sender                int64
		state                 string
	}{
		{"assigned builder", "synchronize", "", tinkerBot, "changes-requested"},
		{"other sender", "synchronize", "", stranger, "needs-human"},
		{"human", "synchronize", "", human, "review"},
		{"retarget by human", "edited", `,"changes":{"base":{"ref":{"from":"main"}}}`, human, "changes-requested"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx, pr := handoffFixture(t)
			fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
			run := openRun(t, fx, fx.item("pr", 13).ID, "review")
			pr.AutoMerge = &struct{}{}
			fx.deliver("pull_request", "edited", prEvent(13, stranger, false)+`,"changes":{"title":{"from":"old"}}`)
			if len(fx.lnch.destroyed) != 0 || pr.AutoMerge == nil {
				t.Fatal("title edit invalidated review")
			}
			if tc.action == "synchronize" {
				pr.Head.SHA = newHead
			} else {
				pr.Base.Ref = "other"
			}
			body := strings.Replace(prEvent(13, tc.sender, false), head, pr.Head.SHA, 1) + tc.changes
			w := fx.deliver("pull_request", tc.action, body)
			if got := fx.state("pr", 13); got != tc.state || pr.Draft != (tc.state == "changes-requested") || pr.AutoMerge != nil {
				t.Fatalf("%s: state=%s draft=%t auto-merge=%v", w.Result, got, pr.Draft, pr.AutoMerge)
			}
			if r, err := fx.store.RunByID(fx.ctx, run.ID); err != nil || r.Status != memory.RunCancelled || !slices.Equal(fx.lnch.destroyed, []int64{run.ID}) {
				t.Fatalf("stale review: %s, %v, destroyed=%v", r.Status, err, fx.lnch.destroyed)
			}
			launches := 1
			var statuses []string
			if tc.state == "review" {
				launches++
				statuses = []string{newHead + " pending"}
			}
			if len(fx.lnch.launched) != launches || !slices.Equal(fx.gh.setStatus, statuses) {
				t.Fatalf("launches %v, statuses %v", fx.lnch.launched, fx.gh.setStatus)
			}
		})
	}
}

func approvedFixture(t *testing.T) (*fixture, *github.PR) {
	t.Helper()
	fx, pr := handoffFixture(t)
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	run := openRun(t, fx, fx.item("pr", 13).ID, "review")
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: cleanReview()}, cleanReviewEnd); err != nil {
		t.Fatal(err)
	}
	fx.now = fx.now.Add(time.Minute)
	fx.gh.reviews[13] = []github.Review{{User: github.User{ID: human}, State: "APPROVED", CommitID: head, SubmittedAt: fx.now}}
	fx.tick()
	if fx.state("pr", 13) != "merging" || pr.AutoMerge == nil {
		t.Fatal("not merging")
	}
	return fx, pr
}

func TestRetryChecksBaseBeforeSuccessAndMerge(t *testing.T) {
	fx, pr := handoffFixture(t)
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	pr.Base.Ref = "other"
	for _, kind := range []loop.EffectKind{loop.EffectSetStatus, loop.EffectEnableAutoMerge} {
		ef := loop.Effect{Item: loop.Key{Kind: "pr", Number: 13}, Kind: kind, Status: loop.StatusSuccess, SHA: head, BaseRef: "main"}
		if o := fx.e.run(fx.ctx, rc, &effectRecord{Effect: ef}, 1, 0); o.escalate == "" {
			t.Errorf("%s on wrong base: %+v", kind, o)
		}
	}
	if len(fx.gh.setStatus) != 0 || len(fx.gh.merged) != 0 {
		t.Fatal("retargeted PR cleared")
	}
}

func TestBuilderPushWithdrawsApproval(t *testing.T) {
	fx, pr := approvedFixture(t)
	pr.Head.SHA = newHead
	fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, newHead, 1))
	if fx.state("pr", 13) != "changes-requested" || !pr.Draft || pr.AutoMerge != nil || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure"}) {
		t.Fatalf("state %s, draft %t, auto-merge %v, statuses %v", fx.state("pr", 13), pr.Draft, pr.AutoMerge, fx.gh.setStatus)
	}
}

func TestWithdrawalSurvivesSupersedingClose(t *testing.T) {
	fx, pr := approvedFixture(t)
	fx.gh.setFail("SetStatus", errBoom)
	pr.Base.Ref = "other"
	fx.deliver("pull_request", "edited", prEvent(13, stranger, false)+`,"changes":{"base":{"ref":{"from":"main"}}}`)
	if fx.state("pr", 13) != "changes-requested" {
		t.Fatal("expected retarget to send PR back")
	}
	if pr.AutoMerge != nil {
		t.Fatal("status failure blocked disabling auto-merge")
	}
	pr.State = "closed"
	fx.deliver("pull_request", "closed", prEvent(13, tinkerBot, false))
	for i := 0; i <= EscalateAfter; i++ {
		fx.tick()
	}
	fx.gh.setFail("SetStatus", nil)
	fx.tick()
	if fx.state("pr", 13) != "closed" || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure"}) {
		t.Fatalf("state %s, statuses %v", fx.state("pr", 13), fx.gh.setStatus)
	}
}

func TestSameAttemptKeepsRevision(t *testing.T) {
	for _, change := range []string{"head", "base", "neither"} {
		t.Run(change, func(t *testing.T) {
			fx, pr := handoffFixture(t)
			fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
			run := openRun(t, fx, fx.item("pr", 13).ID, "review")
			switch change {
			case "head":
				pr.Head.SHA = newHead
			case "base":
				pr.Base.Ref = "other"
			}
			if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, SameAttempt: true, Err: "never started"}, memory.RunEnd{Status: "failed"}); err != nil {
				t.Fatal(err)
			}
			if change == "neither" {
				if len(fx.lnch.launched) != 2 || fx.state("pr", 13) != "review" {
					t.Fatal("matching review did not retry")
				}
			} else if len(fx.lnch.launched) != 1 || !pr.Draft || fx.state("pr", 13) != "changes-requested" {
				t.Fatal("retry substituted a new revision")
			}
		})
	}
}

func TestApprovalDrift(t *testing.T) {
	for _, change := range []string{"late human push", "lost push", "lost retarget"} {
		t.Run(change, func(t *testing.T) {
			fx, pr := approvedFixture(t)
			want := "needs-human"
			if change == "lost retarget" {
				pr.Base.Ref = "other"
				want = "changes-requested"
			} else {
				pr.Head.SHA = newHead
			}
			if change == "late human push" {
				fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, human, false), head, strings.Repeat("3", 40), 1))
			} else {
				fx.tick()
			}
			if fx.state("pr", 13) != want || pr.AutoMerge != nil || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure"}) {
				t.Fatalf("state %s auto-merge %v statuses %v", fx.state("pr", 13), pr.AutoMerge, fx.gh.setStatus)
			}
		})
	}
}

func TestConsecutivePushes(t *testing.T) {
	for _, sender := range []int64{tinkerBot, human, stranger} {
		fx, pr := approvedFixture(t)
		pr.Head.SHA = newHead
		fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, strings.Repeat("3", 40), 1))
		if fx.state("pr", 13) != "needs-human" || pr.AutoMerge != nil || !slices.Contains(fx.gh.setStatus, head+" failure") {
			t.Fatal("old approval survived push with unknown sender")
		}
		fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, sender, false), head, newHead, 1))
		want := map[int64]string{tinkerBot: "changes-requested", human: "review", stranger: "needs-human"}[sender]
		if state := fx.state("pr", 13); state != want || pr.Draft != (sender == tinkerBot) {
			t.Fatalf("sender %d: state %s draft %t", sender, state, pr.Draft)
		}
	}
}

func TestPushAfterDriftEscalation(t *testing.T) {
	for _, mergeCheck := range []bool{false, true} {
		fx, pr := approvedFixture(t)
		pr.Head.SHA = strings.Repeat("3", 40)
		if mergeCheck {
			pr.Draft = true // head drift must take precedence over draft
			rc, err := fx.e.openRepo(fx.ctx, fx.repo)
			if err != nil {
				t.Fatal(err)
			}
			key := loop.Key{Kind: "pr", Number: 13}
			_, stop := fx.e.mergeTarget(fx.ctx, rc, loop.Effect{Item: key, SHA: head, BaseRef: "main"})
			if stop == nil || stop.movedHead != pr.Head.SHA {
				t.Fatal("merge check missed drift")
			}
			fx.e.escalateKey(fx.ctx, rc, key, stop.escalate, stop.movedHead, stop.retargeted)
		} else {
			fx.tick()
		}
		if fx.state("pr", 13) != "needs-human" || pr.AutoMerge != nil {
			t.Fatal("missed drift escalation")
		}
		pr.Head.SHA = newHead
		fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, strings.Repeat("3", 40), 1))
		if fx.state("pr", 13) != "needs-human" {
			t.Fatal("obsolete delivery resolved drift")
		}
		fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, newHead, 1))
		if fx.state("pr", 13) != "changes-requested" || !pr.Draft {
			t.Fatal("latest verified push did not resolve drift")
		}
	}
}

func TestPushWaitsForCapacity(t *testing.T) {
	fx, pr := approvedFixture(t)
	pr.Head.SHA = newHead
	fx.tick()
	fx.gh.openPR(21, 20)
	busy := fx.seed("pr", 21, 20, "review")
	fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, newHead, 1))
	fx.tick()
	if fx.state("pr", 13) != "needs-human" || pr.Draft {
		t.Fatal("push exceeded WIP")
	}
	if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{ItemID: busy.ID, From: "review", To: "closed", InputKind: "dashboard", Actor: "test"}); err != nil {
		t.Fatal(err)
	}
	fx.tick()
	if fx.state("pr", 13) != "changes-requested" || !pr.Draft {
		t.Fatal("verified push was lost while waiting for WIP")
	}
}

func TestWithdrawalRespectsNewerGate(t *testing.T) {
	t.Run("before close", func(t *testing.T) { checkNewerGate(t, true) })
	t.Run("before retry", func(t *testing.T) { checkNewerGate(t, false) })
}

func checkNewerGate(t *testing.T, beforeClose bool) {
	fx, pr := approvedFixture(t)
	closePR := func() {
		pr.State = "closed"
		fx.deliver("pull_request", "closed", prEvent(13, tinkerBot, false))
	}
	if !beforeClose {
		fx.gh.setFail("SetStatus", errBoom)
		closePR()
		fx.gh.setFail("SetStatus", nil)
	}
	// Another PR opens a new gate on the same SHA before the retry.
	it := fx.seed("pr", 14, 12, "review")
	fx.gh.openPR(14, 12)
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	item := *toLoop(&it)
	res := loop.Result{Changes: []loop.Change{{Item: item, To: loop.StateAwaitingMerge}}, Effects: []loop.Effect{{Kind: loop.EffectSetStatus, Item: item.Key(), SHA: head, Status: loop.StatusPending}}}
	if err := fx.e.commit(fx.ctx, rc, res, meta{kind: "verdict", actor: "test"}, nil); err != nil {
		t.Fatal(err)
	}
	if beforeClose {
		closePR()
	}
	fx.e.retryEffects(fx.ctx, rc, fx.item("pr", 13))
	_, rs := fx.latestEffects("pr", 13)
	if rs[0].Result.Status != statusOK || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " pending", head + " pending"}) {
		t.Fatalf("withdrawal %+v, statuses %v", rs[0], fx.gh.setStatus)
	}
}

func TestHumanPushAfterRetarget(t *testing.T) {
	fx, pr := approvedFixture(t)
	pr.Head.SHA, pr.Base.Ref = newHead, "other"
	fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, human, false), head, newHead, 1))
	if !pr.Draft || fx.state("pr", 13) != "changes-requested" || len(fx.lnch.launched) != 1 || pr.AutoMerge != nil {
		t.Fatal("human push launched against a different base")
	}
}

func TestHumanPushOnDraft(t *testing.T) {
	fx, pr := handoffFixture(t)
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	pr.Head.SHA = newHead
	fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, tinkerBot, false), head, newHead, 1))
	pr.Head.SHA = head
	fx.deliver("pull_request", "synchronize", prEvent(13, human, true))
	if !pr.Draft || fx.state("pr", 13) != "changes-requested" || len(fx.lnch.launched) != 1 || len(fx.gh.setStatus) != 0 {
		t.Fatal("human push launched review of draft")
	}
	pr.Draft = false
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	if len(fx.lnch.launched) != 2 {
		t.Fatal("ready did not start next review")
	}
}

func TestLegacyRequeueWithdrawal(t *testing.T) {
	fx, pr := approvedFixture(t)
	id := fx.item("pr", 13).ID
	for _, states := range [][2]string{{"merging", "needs-human"}, {"needs-human", "merging"}} {
		if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{ItemID: id, From: states[0], To: states[1], InputKind: "dashboard", Actor: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	pr.Head.SHA = newHead
	fx.tick()
	if pr.AutoMerge != nil || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure"}) {
		t.Fatalf("lost original approval: %v", fx.gh.setStatus)
	}
}

func TestWithdrawalMissingTarget(t *testing.T) {
	fx, pr := approvedFixture(t)
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	rec := effectRecord{Effect: loop.Effect{Item: loop.Key{Kind: "pr", Number: 13}, Kind: loop.EffectWithdrawApproval}}
	if o := fx.e.run(fx.ctx, rc, &rec, 1, 0); o.err == nil || rec.StatusWithdrawn || pr.AutoMerge != nil {
		t.Fatalf("missing target: %+v, auto-merge %v", o, pr.AutoMerge)
	}
}

func TestRequeueNeedsFreshApproval(t *testing.T) {
	fx, pr := approvedFixture(t)
	fx.now = fx.now.Add(48 * time.Hour)
	fx.tick()
	if fx.state("pr", 13) != "needs-human" || pr.AutoMerge != nil || !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success", head + " failure"}) {
		t.Fatalf("stale merge: state %s statuses %v", fx.state("pr", 13), fx.gh.setStatus)
	}
	if _, err := fx.e.Act(fx.ctx, fx.repo.ID, "pr", 13, loop.DashboardInput{Action: loop.ActionRequeue, Actor: "human", ActorID: human}); err != nil {
		t.Fatal(err)
	}
	fx.tick()
	if fx.state("pr", 13) != "awaiting-merge" || pr.AutoMerge != nil || fx.gh.setStatus[3] != head+" pending" {
		t.Fatal("old approval was reused or gate not reopened")
	}
	fx.now = fx.now.Add(time.Minute)
	fx.gh.reviews[13][0].SubmittedAt = fx.now
	fx.tick()
	if fx.state("pr", 13) != "merging" || pr.AutoMerge == nil {
		t.Fatal("fresh approval did not merge")
	}
}

// A stranger's push while merging withdraws approval and escalates. A
// later signed push by the builder or a human resolves that hold through a
// fresh handoff or review, never by restoring the withdrawn approval.
func TestTrustedPushResolvesStrangerPush(t *testing.T) {
	for _, sender := range []int64{tinkerBot, human} {
		fx, pr := approvedFixture(t)
		pr.Head.SHA = newHead
		fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, stranger, false), head, newHead, 1))
		if fx.state("pr", 13) != "needs-human" || pr.AutoMerge != nil {
			t.Fatalf("stranger push left %s, auto-merge %v", fx.state("pr", 13), pr.AutoMerge)
		}
		third := strings.Repeat("3", 40)
		pr.Head.SHA = third
		fx.deliver("pull_request", "synchronize", strings.Replace(prEvent(13, sender, false), head, third, 1))
		want := map[int64]string{tinkerBot: "changes-requested", human: "review"}[sender]
		if state := fx.state("pr", 13); state != want {
			t.Fatalf("sender %d: state %s, want %s", sender, state, want)
		}
		if n := slices.Index(fx.gh.setStatus, head+" success"); slices.Contains(fx.gh.setStatus[n+1:], head+" success") || pr.AutoMerge != nil {
			t.Fatal("approval came back")
		}
	}
}

// A worker that dies without a verdict after a push must not hide it.
func TestErroredReviewAfterPush(t *testing.T) {
	fx, pr := handoffFixture(t)
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	run := openRun(t, fx, fx.item("pr", 13).ID, "review")
	pr.Head.SHA = newHead
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Err: "timeout"}, memory.RunEnd{Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	if !pr.Draft || fx.state("pr", 13) != "changes-requested" {
		t.Fatalf("worker error hid a moved head: state %s, draft %t", fx.state("pr", 13), pr.Draft)
	}
}
