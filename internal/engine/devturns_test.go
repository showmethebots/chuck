package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// Merges take turns on dev (#193): a clean review while another PR is on
// dev moves to merging with chuck/loop pending and no auto-merge, and the
// tick approves it once dev is free. The PR on dev holds no WIP slot.
func TestMergeWaitsWhileAnotherPRIsOnDev(t *testing.T) {
	fx := newFixture(t)
	fx.gh.loopJSON = strings.Replace(validLoop, `"auto_advance": true,`, `"auto_advance": true, "auto_merge": true,`, 1)
	fx.discover()
	fx.seed("issue", 8, 0, "in-pr")
	onDev := fx.seed("pr", 9, 8, "validating")
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")
	v := postedClean(fx, 13, "### PR review\n\nNo issues found at "+head+". Ran: code-review, security-review.\n")

	res, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, cleanReviewEnd)
	if err != nil {
		t.Fatal(err)
	}
	if got := fx.state("pr", 13); got != "merging" {
		t.Fatalf("state %q (%s); want merging", got, res.Reason)
	}
	if !slices.Equal(fx.gh.setStatus, []string{head + " pending"}) {
		t.Errorf("statuses %v; want pending on the reviewed head while #9 is on dev", fx.gh.setStatus)
	}
	if n := fx.gh.count("AutoMerge"); n != 0 {
		t.Errorf("AutoMerge called %d times while #9 is on dev", n)
	}

	fx.tick()
	if n := fx.gh.count("AutoMerge"); n != 0 {
		t.Errorf("AutoMerge called %d times while #9 is still on dev", n)
	}

	if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{ItemID: onDev.ID, From: "validating", To: "awaiting-prod-approval", InputKind: "dashboard", Actor: "test"}); err != nil {
		t.Fatal(err)
	}
	fx.tick()
	if got := fx.state("pr", 13); got != "merging" {
		dumpTransitions(t, fx, "pr", 13)
		t.Fatalf("state %q; want merging", got)
	}
	if !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success"}) {
		t.Errorf("statuses %v; want success once dev is free", fx.gh.setStatus)
	}
	if n := fx.gh.count("AutoMerge"); n != 1 {
		t.Errorf("AutoMerge called %d times; want 1 once dev is free", n)
	}
}

func dumpTransitions(t *testing.T, fx *fixture, kind string, n int) {
	trs, _ := fx.store.Transitions(fx.ctx, fx.item(kind, n).ID)
	for _, tr := range trs {
		t.Logf("%s -> %s: %s %s", tr.From, tr.To, tr.Reason, tr.Effects)
	}
}

// An approved PR in merging holds dev, since GitHub may merge it at any
// time; one waiting its turn holds nothing, and its target is the head its
// pending status names, so a push or a withdrawal still binds to it.
func TestOnDevCountsApprovedMergesOnly(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	inMerging := func(n int, ef loop.Effect) memory.Item {
		c, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{
			New: &memory.Item{RepoID: fx.repo.ID, Kind: "pr", Number: n},
			To:  "merging", InputKind: "verdict", Actor: "chuck",
			Effects: encodeRecords([]effectRecord{{Effect: ef, Result: effectResult{Status: statusOK}}}),
		})
		if err != nil {
			t.Fatal(err)
		}
		it, err := fx.store.ItemByID(fx.ctx, c[0].ItemID)
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	approved := inMerging(9, loop.Effect{Kind: loop.EffectEnableAutoMerge, Item: loop.Key{Kind: "pr", Number: 9}, SHA: head, BaseRef: "main"})
	waiting := inMerging(11, loop.Effect{Kind: loop.EffectSetStatus, Item: loop.Key{Kind: "pr", Number: 11}, SHA: newHead, BaseRef: "main",
		Status: loop.StatusPending, Text: "waiting for #9 to finish on dev"})
	fx.seed("pr", 15, 0, "validating")
	fx.seed("issue", 16, 0, "building")

	items, err := fx.store.Items(fx.ctx, fx.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fx.e.onDev(fx.ctx, items, &waiting)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []int{9, 15}) {
		t.Errorf("on dev for #11 = %v; want [9 15]", got)
	}
	if got, _ := fx.e.onDev(fx.ctx, items, &approved); !slices.Equal(got, []int{15}) {
		t.Errorf("on dev for #9 = %v; want [15]: a waiting PR holds nothing", got)
	}

	tr, err := fx.store.LatestTransition(fx.ctx, waiting.ID)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := decodeRecords(tr.Effects)
	if err != nil {
		t.Fatal(err)
	}
	target, err := fx.e.approvalTarget(fx.ctx, waiting.ID, rs)
	if err != nil {
		t.Fatal(err)
	}
	if target.SHA != newHead || target.BaseRef != "main" || target.Kind != loop.EffectSetStatus {
		t.Errorf("waiting target = %+v; want the pending status on %s", target, newHead)
	}
}

// Leaving merging while waiting fails the waited head, as it would an
// approval: no later approval can be read from it.
func TestLeavingAWaitFailsTheWaitedHead(t *testing.T) {
	fx := newFixture(t)
	fx.gh.loopJSON = strings.Replace(validLoop, `"auto_advance": true,`, `"auto_advance": true, "auto_merge": true,`, 1)
	fx.discover()
	fx.seed("pr", 9, 0, "validating")
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")
	v := postedClean(fx, 13, "### PR review\n\nNo issues found at "+head+". Ran: code-review, security-review.\n")
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, cleanReviewEnd); err != nil {
		t.Fatal(err)
	}
	w := fx.deliver("pull_request", "closed", `"number":13,"pull_request":{"number":13,"merged":false,"head":{"sha":"`+head+`"}},"sender":{"id":1}`)
	if got := fx.state("pr", 13); got != "closed" {
		t.Fatalf("state %q (%s); want closed", got, w.Result)
	}
	if !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " failure"}) {
		t.Errorf("statuses %v; want the waited head failed", fx.gh.setStatus)
	}
}

// A wait that came from a clean review checks again, when dev frees, the
// facts that hold a merge for a human: here auto_merge was turned off.
func TestAWaitedCleanReviewIsHeldAgain(t *testing.T) {
	fx := newFixture(t)
	fx.gh.loopJSON = strings.Replace(validLoop, `"auto_advance": true,`, `"auto_advance": true, "auto_merge": true,`, 1)
	fx.discover()
	onDev := fx.seed("pr", 9, 0, "validating")
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")
	v := postedClean(fx, 13, "### PR review\n\nNo issues found at "+head+". Ran: code-review, security-review.\n")
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, cleanReviewEnd); err != nil {
		t.Fatal(err)
	}
	if ok, err := fx.e.cameFromApproval(fx.ctx, pr.ID); err != nil || ok {
		t.Fatalf("came from approval = %v, %v; want false for a clean review", ok, err)
	}
	fx.gh.loopJSON, fx.gh.loopSHA = validLoop, "blob2" // auto_merge off
	fx.discover()
	if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{ItemID: onDev.ID, From: "validating", To: "awaiting-prod-approval", InputKind: "dashboard", Actor: "test"}); err != nil {
		t.Fatal(err)
	}
	fx.tick()
	if got := fx.state("pr", 13); got != "awaiting-merge" {
		dumpTransitions(t, fx, "pr", 13)
		t.Fatalf("state %q; want awaiting-merge", got)
	}
	if n := fx.gh.count("AutoMerge"); n != 0 {
		t.Errorf("AutoMerge called %d times; want none once auto_merge is off", n)
	}
	if last := fx.gh.setStatus[len(fx.gh.setStatus)-1]; last != head+" pending" {
		t.Errorf("statuses %v; want pending last", fx.gh.setStatus)
	}
}

func TestCameFromApproval(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	it := fx.seed("pr", 13, 0, "awaiting-merge")
	for _, to := range []string{"merging", "merging"} {
		from := fx.state("pr", 13)
		if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{ItemID: it.ID, From: from, To: to, InputKind: "tick", Actor: "chuck"}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := fx.e.cameFromApproval(fx.ctx, it.ID); err != nil || !ok {
		t.Errorf("came from approval = %v, %v; want true from awaiting-merge, past a same-state row", ok, err)
	}
}
