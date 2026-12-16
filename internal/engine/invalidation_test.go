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

func TestLateBuilderPushAndReviewClose(t *testing.T) {
	for _, merged := range []bool{false, true} {
		fx, _ := handoffFixture(t)
		body := prEvent(13, tinkerBot, false)
		fx.deliver("pull_request", "ready_for_review", body)
		run := openRun(t, fx, fx.item("pr", 13).ID, "review")
		fx.deliver("pull_request", "synchronize", body)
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
		if o := fx.e.run(fx.ctx, rc, ef, 1, 0); o.escalate == "" {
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
