package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

func labeled(number int, label string, sender int64) string {
	return fmt.Sprintf(`"issue":{"number":%d,"title":"t"},"label":{"name":%q},"sender":{"id":%d,"login":"x"}`, number, label, sender)
}

func TestLabelWebhookStartsIntake(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	w := fx.deliver("issues", "labeled", labeled(12, loop.LabelIntake, human))
	if w.HandledAt.IsZero() || !strings.Contains(w.Result, "issue#12 → intake") {
		t.Fatalf("webhook result %q, handled %v", w.Result, w.HandledAt)
	}
	if got := fx.state("issue", 12); got != "intake" {
		t.Fatalf("state %q; want intake", got)
	}
	tr, rs := fx.latestEffects("issue", 12)
	if tr.InputKind != "webhook" || tr.InputRef != "d-1" || tr.ConfigSHA != "blob1" {
		t.Errorf("transition %+v", tr)
	}
	if got := statuses(rs); got != "state_label=ok launch=ok" {
		t.Errorf("effects %s", got)
	}
	if !slices.Equal(fx.lnch.launched, []string{"issue#12:intake"}) {
		t.Errorf("launched %v", fx.lnch.launched)
	}
}

func TestNonHumanLabelAndOtherInstallationDoNothing(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	if w := fx.deliver("issues", "labeled", labeled(12, loop.LabelIntake, stranger)); !strings.Contains(w.Result, "non-human") {
		t.Errorf("stranger's label: %q", w.Result)
	}
	payload := fmt.Sprintf(`{"action":"labeled","installation":{"id":99},"repository":{"id":%d,"full_name":"showmethebots/demos"},%s}`,
		repoGHID, labeled(12, loop.LabelIntake, human))
	if res, err := fx.e.handleWebhook(fx.ctx, memory.Webhook{Event: "issues", Action: "labeled", Payload: []byte(payload)}); err != nil ||
		!strings.Contains(res, "installation 99") {
		t.Errorf("other installation: %q, %v", res, err)
	}
	// The unsigned event name must match the signed payload's shape.
	if res, _ := fx.e.handleWebhook(fx.ctx, memory.Webhook{Event: "pull_request", Action: "labeled", Payload: []byte(payload)}); !strings.Contains(res, "does not match") {
		t.Errorf("mismatched event: %q", res)
	}
	if _, err := fx.store.ItemByNumber(fx.ctx, fx.repo.ID, "issue", 12); !errors.Is(err, memory.ErrNotFound) {
		t.Errorf("an item was created: %v", err)
	}
}

// Issue #26: "effect failure leaves committed state and the error on the
// row; retry on tick".
func TestEffectFailureKeepsStateAndTickRetries(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.gh.setFail("AddLabel", errBoom)
	fx.deliver("issues", "labeled", labeled(12, loop.LabelIntake, human))
	if got := fx.state("issue", 12); got != "intake" {
		t.Fatalf("state %q; the failed label must not undo the committed state", got)
	}
	_, rs := fx.latestEffects("issue", 12)
	if got := statuses(rs); got != "state_label=failed launch=pending" {
		t.Fatalf("effects %s; want the failure recorded and the rest left pending", got)
	}
	if !strings.Contains(rs[0].Result.Error, "github is down") {
		t.Errorf("error %q not on the row", rs[0].Result.Error)
	}
	if len(fx.lnch.launched) != 0 {
		t.Error("an effect ran after the one that failed")
	}

	fx.gh.setFail("AddLabel", nil)
	fx.tick()
	_, rs = fx.latestEffects("issue", 12)
	if got := statuses(rs); got != "state_label=ok launch=ok" {
		t.Fatalf("after the tick: %s", got)
	}
	if !slices.Equal(fx.lnch.launched, []string{"issue#12:intake"}) {
		t.Errorf("launched %v; want one launch", fx.lnch.launched)
	}
}

// Issue #26: "escalation after three".
func TestEffectFailingThreeTicksEscalates(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.lnch.err = errBoom
	fx.deliver("issues", "labeled", labeled(12, loop.LabelIntake, human))
	for i := 1; i <= EscalateAfter; i++ {
		if got := fx.state("issue", 12); got != "intake" {
			t.Fatalf("before tick %d: state %q", i, got)
		}
		fx.tick()
	}
	it := fx.item("issue", 12)
	if it.State != "needs-human" || it.EscalatedFrom != "intake" {
		t.Fatalf("state %q from %q; want needs-human from intake", it.State, it.EscalatedFrom)
	}
	trs, _ := fx.store.Transitions(fx.ctx, it.ID)
	last := trs[len(trs)-1]
	if !strings.Contains(last.Reason, "launch failed 3 ticks running") {
		t.Errorf("reason %q", last.Reason)
	}
	rs, _ := decodeRecords(trs[len(trs)-2].Effects)
	if got := statuses(rs); got != "state_label=ok launch=abandoned" {
		t.Errorf("the failing row: %s", got)
	}
	// The escalation mentions the human, once.
	comments := fx.gh.issue(12).comments
	if len(comments) != 1 || !strings.Contains(comments[0].Body, "@cwinters8") {
		t.Fatalf("comments %+v", comments)
	}
	fx.tick()
	if n := len(fx.gh.issue(12).comments); n != 1 {
		t.Errorf("%d comments after another tick; a retried mention must not post twice", n)
	}
}

func reviewRun(t *testing.T, fx *fixture, itemID int64, sha string) {
	t.Helper()
	r, err := fx.store.InsertRun(fx.ctx, memory.Run{ItemID: itemID, Stage: "review", Image: "i", Model: "m",
		Credential: "api_key", Prompt: "p", SchemaName: "review", Ref: "r", BaseRef: "main", TokenHash: strings.Repeat("a", 64),
		DeadlineAt: fx.now.Add(time.Hour)}, fx.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.store.MarkRunRunning(fx.ctx, r.ID, fx.now); err != nil {
		t.Fatal(err)
	}
	v := fmt.Sprintf(`{"outcome":"posted","summary":"s","reviewed_sha":%q,"comment_url":"https://x","comment_sha256":"","findings_count":0,"skills_not_run":[]}`, sha)
	if err := fx.store.EndRun(fx.ctx, r.ID, memory.RunEnd{Status: "finished", VerdictJSON: v}, fx.now); err != nil {
		t.Fatal(err)
	}
}

func openRun(t *testing.T, fx *fixture, itemID int64, stage string) memory.Run {
	t.Helper()
	base := ""
	if stage == "review" {
		base = "main" // as Launch records it for a PR based on main
	}
	r, err := fx.store.InsertRun(fx.ctx, memory.Run{ItemID: itemID, Stage: stage, Image: "i", Model: "m",
		Credential: "api_key", Prompt: "p", SchemaName: stage, Ref: "r", BaseRef: base, TokenHash: strings.Repeat("b", 64),
		DeadlineAt: fx.now.Add(time.Hour)}, fx.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.store.MarkRunRunning(fx.ctx, r.ID, fx.now); err != nil {
		t.Fatal(err)
	}
	return r
}

// cleanReviewEnd records cleanReview as its run's verdict, so the PR's
// reviewed sha is head.
var cleanReviewEnd = memory.RunEnd{Status: "finished", VerdictJSON: `{"outcome":"posted","summary":"s","reviewed_sha":"` + head +
	`","comment_url":"https://x","comment_sha256":"","findings_count":0,"skills_not_run":[]}`}

// cleanReview is a review that posted no findings on head.
func cleanReview() *loop.Verdict {
	return &loop.Verdict{Stage: config.StageReview, Outcome: "posted",
		Review: &loop.ReviewVerdict{Outcome: "posted", ReviewedSHA: head, CommentURL: "https://x"}}
}

// Issue #26: "merge not retried when the head moved".
func TestLauncherEscalationGoesStraightToAHuman(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.lnch.err = &Escalation{Reason: "budget: $100.00 spent this month, at the $100.00 cap"}
	fx.deliver("issues", "labeled", labeled(12, loop.LabelIntake, human))
	it := fx.item("issue", 12)
	if it.State != "needs-human" || it.EscalatedFrom != "intake" {
		t.Fatalf("state %q from %q; want needs-human from intake without waiting for ticks", it.State, it.EscalatedFrom)
	}
	trs, _ := fx.store.Transitions(fx.ctx, it.ID)
	if last := trs[len(trs)-1]; !strings.HasPrefix(last.Reason, "budget") {
		t.Errorf("reason %q", last.Reason)
	}
	rs, _ := decodeRecords(trs[len(trs)-2].Effects)
	if got := statuses(rs); got != "state_label=ok launch=abandoned" {
		t.Errorf("the launch row: %s", got)
	}
	fx.lnch.err = nil
	fx.tick()
	if len(fx.lnch.launched) != 0 {
		t.Errorf("an abandoned launch was retried: %v", fx.lnch.launched)
	}
}

// With auto_merge on, a clean review of a PR that changes no risk path
// merges with no human: the review run's recorded base reaches the
// verdict's facts, so the base check passes for a PR on main.
func TestCleanReviewMergesWithAutoMerge(t *testing.T) {
	fx := newFixture(t)
	fx.gh.loopJSON = strings.Replace(validLoop, `"auto_advance": true,`, `"auto_advance": true, "auto_merge": true,`, 1)
	fx.discover()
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
	if !slices.Equal(fx.gh.setStatus, []string{head + " success"}) {
		t.Errorf("statuses %v; want success on the reviewed head only", fx.gh.setStatus)
	}
	if n := fx.gh.count("AutoMerge"); n != 1 {
		t.Errorf("AutoMerge called %d times; want 1", n)
	}
}

// postedClean posts body on PR n as chuck's App and returns a clean review
// verdict naming that comment.
func postedClean(fx *fixture, n int, body string) *loop.Verdict {
	url := fmt.Sprintf("https://github.com/showmethebots/demos/pull/%d#issuecomment-77", n)
	fx.gh.mu.Lock()
	fx.gh.issue(n).comments = append(fx.gh.issue(n).comments,
		github.IssueComment{ID: 77, HTMLURL: url, Body: body, User: github.User{ID: bot}})
	fx.gh.mu.Unlock()
	sum := sha256.Sum256([]byte(body))
	v := cleanReview()
	v.Review.CommentURL, v.Review.CommentSHA256 = url, hex.EncodeToString(sum[:])
	return v
}

// A clean verdict merges with no human only when its comment says so:
// chuck's App posted it, unedited, in pr-review's clean shape for the head.
func TestCleanVerdictNeedsACleanComment(t *testing.T) {
	const notClean = "does not say no issues were found"
	cases := []struct {
		name string
		edit func(fx *fixture, v *loop.Verdict)
		want string
	}{
		{"withheld at a stop condition", func(fx *fixture, v *loop.Verdict) {
			*v = *postedClean(fx, 13, "### PR review\n\nwithheld: below High at a stop condition\n")
		}, notClean},
		{"no comment posted", func(fx *fixture, v *loop.Verdict) { v.Review.CommentURL, v.Review.CommentSHA256 = "", "" },
			"the review posted no comment of its own"},
		// Docket PR 47: a clean comment, but the verdict counted a finding
		// the comment leaves out. It is held, not sent to the builder.
		{"findings the clean comment leaves out", func(fx *fixture, v *loop.Verdict) { v.Review.FindingsCount = 1 },
			"the review counted 1 finding its comment does not list"},
		{"clean for another head", func(fx *fixture, v *loop.Verdict) {
			*v = *postedClean(fx, 13, "### PR review\n\nNo issues found at "+newHead+".\n")
		}, notClean},
		{"hash does not match", func(fx *fixture, v *loop.Verdict) { v.Review.CommentSHA256 = strings.Repeat("0", 64) }, notClean},
		{"posted by someone else", func(fx *fixture, v *loop.Verdict) {
			fx.gh.mu.Lock()
			fx.gh.issue(13).comments[0].User.ID = human
			fx.gh.mu.Unlock()
		}, notClean},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.gh.loopJSON = strings.Replace(validLoop, `"auto_advance": true,`, `"auto_advance": true, "auto_merge": true,`, 1)
			fx.discover()
			fx.seed("issue", 12, 0, "in-pr")
			pr := fx.seed("pr", 13, 12, "review")
			fx.gh.openPR(13, 12)
			run := openRun(t, fx, pr.ID, "review")
			v := postedClean(fx, 13, "### PR review\n\nNo issues found at "+head+".\n")
			c.edit(fx, v)
			res, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, cleanReviewEnd)
			if err != nil {
				t.Fatal(err)
			}
			if got := fx.state("pr", 13); got != "awaiting-merge" {
				t.Fatalf("state %q (%s); want awaiting-merge", got, res.Reason)
			}
			if !strings.Contains(res.Reason, c.want) {
				t.Errorf("reason %q", res.Reason)
			}
			if n := fx.gh.count("AutoMerge"); n != 0 {
				t.Errorf("AutoMerge called %d times", n)
			}
		})
	}
}

func TestMergeNotRetriedWhenHeadMoved(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")

	fx.gh.setFail("AutoMerge", errBoom)
	res, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: cleanReview()}, cleanReviewEnd)
	if err != nil {
		t.Fatal(err)
	}
	if got := fx.state("pr", 13); got != "awaiting-merge" {
		t.Fatalf("state %q (%s); want awaiting-merge: auto_merge is off", got, res.Reason)
	}
	fx.now = fx.now.Add(time.Minute)
	fx.gh.clock = func() time.Time { return fx.now }
	fx.gh.labelBy(13, loop.LabelApproveMerge, human)
	fx.tick()
	if got := fx.state("pr", 13); got != "merging" {
		t.Fatalf("state %q after approval; want merging", got)
	}
	_, rs := fx.latestEffects("pr", 13)
	if got := statuses(rs); got != "state_label=ok set_status=ok enable_auto_merge=failed" {
		t.Fatalf("effects %s", got)
	}
	if !slices.Equal(fx.gh.setStatus, []string{head + " pending", head + " success"}) {
		t.Errorf("statuses %v", fx.gh.setStatus)
	}

	// Someone pushes before the tick. The new head was never reviewed.
	tried := fx.gh.count("AutoMerge")
	fx.gh.setFail("AutoMerge", nil)
	fx.gh.prs[13].Head.SHA = newHead
	fx.tick()
	if n := fx.gh.count("AutoMerge"); n != tried {
		t.Errorf("AutoMerge called %d times after the head moved, %d before; the moved head must not be merged", n, tried)
	}
	it := fx.item("pr", 13)
	if it.State != "needs-human" {
		t.Fatalf("state %q; want needs-human", it.State)
	}
	trs, _ := fx.store.Transitions(fx.ctx, it.ID)
	if r := trs[len(trs)-1].Reason; !strings.Contains(r, "head moved") {
		t.Errorf("reason %q", r)
	}
}

func TestMergeRetriedWhileHeadHolds(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")
	fx.gh.setFail("AutoMerge", errBoom)
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: cleanReview()}, cleanReviewEnd); err != nil {
		t.Fatal(err)
	}
	fx.now = fx.now.Add(time.Minute)
	fx.gh.clock = func() time.Time { return fx.now }
	fx.gh.labelBy(13, loop.LabelApproveMerge, human)
	fx.tick() // approves; the merge fails
	fx.gh.setFail("AutoMerge", nil)
	fx.tick()
	if !slices.Equal(fx.gh.merged, []string{"#13 " + head + " SQUASH"}) {
		t.Errorf("merged %v", fx.gh.merged)
	}
	if got := fx.state("pr", 13); got != "merging" {
		t.Errorf("state %q", got)
	}
}

func TestSecondVerdictChangesNothing(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")
	in := loop.VerdictInput{RunID: run.ID, Verdict: cleanReview()}
	if _, err := fx.e.Verdict(fx.ctx, in, memory.RunEnd{Status: "finished"}); err != nil {
		t.Fatal(err)
	}
	before, _ := fx.store.Transitions(fx.ctx, pr.ID)
	if _, err := fx.e.Verdict(fx.ctx, in, memory.RunEnd{Status: "finished"}); !errors.Is(err, memory.ErrStale) && err != nil {
		t.Fatalf("second verdict: %v", err)
	}
	after, _ := fx.store.Transitions(fx.ctx, pr.ID)
	if len(after) != len(before) {
		t.Errorf("a second verdict wrote %d transitions", len(after)-len(before))
	}
	if r, _ := fx.store.RunByID(fx.ctx, run.ID); r.Status != "finished" {
		t.Errorf("run %s", r.Status)
	}
}

// Issue #26: "invalid loop.json launches nothing".
func TestInvalidLoopJSONLaunchesNothing(t *testing.T) {
	fx := newFixture(t)
	fx.gh.loopJSON = `{"default_branch": "main", "wip_limit": 0}`
	fx.discover()
	if fx.repo.Enabled {
		t.Fatal("a repo with an invalid loop.json is enabled")
	}
	if fx.repo.ConfigJSON == "" || fx.repo.ConfigSHA != "blob1" {
		t.Errorf("the invalid config is not recorded for the dashboard: %+v", fx.repo)
	}
	w := fx.deliver("issues", "labeled", labeled(12, loop.LabelIntake, human))
	if !strings.Contains(w.Result, "not in the loop") {
		t.Errorf("result %q", w.Result)
	}
	fx.gh.labelBy(12, loop.LabelIntake, human)
	fx.tick()
	if _, err := fx.store.ItemByNumber(fx.ctx, fx.repo.ID, "issue", 12); !errors.Is(err, memory.ErrNotFound) {
		t.Errorf("an item was created: %v", err)
	}
	if len(fx.lnch.launched) != 0 {
		t.Errorf("launched %v", fx.lnch.launched)
	}

	// A default_branch that is not the repo's is invalid too: deploy runs
	// would never match it.
	fx.gh.loopJSON = strings.Replace(validLoop, `"default_branch": "main"`, `"default_branch": "trunk"`, 1)
	fx.tick()
	if r, _ := fx.store.RepoByName(fx.ctx, "showmethebots", "demos"); r.Enabled {
		t.Error("enabled with a mismatched default_branch")
	}
}

func TestDeletingLoopJSONIsTheKillSwitch(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	if !fx.repo.Enabled {
		t.Fatal("not enabled with a valid loop.json")
	}
	fx.gh.loopJSON = ""
	fx.tick()
	r, _ := fx.store.RepoByName(fx.ctx, "showmethebots", "demos")
	if r.Enabled || r.ConfigJSON != "" {
		t.Errorf("after deleting loop.json: %+v", r)
	}
	// And a failed read changes nothing.
	fx.gh.loopJSON = validLoop
	fx.tick()
	fx.gh.setFail("ReadFile", errBoom)
	fx.tick()
	if r, _ := fx.store.RepoByName(fx.ctx, "showmethebots", "demos"); !r.Enabled {
		t.Error("a failed read of loop.json switched the loop off")
	}
}

// GitHub does not retry failed deliveries; the tick finds what they would
// have done.
func TestTickReplaysMissedLabels(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.gh.labelBy(12, loop.LabelIntake, human)
	fx.gh.labelBy(14, loop.LabelIntake, stranger)
	fx.tick()
	if got := fx.state("issue", 12); got != "intake" {
		t.Errorf("#12 %q; want intake from the replayed label", got)
	}
	if _, err := fx.store.ItemByNumber(fx.ctx, fx.repo.ID, "issue", 14); !errors.Is(err, memory.ErrNotFound) {
		t.Error("a stranger's label was replayed")
	}
	tr, _ := fx.latestEffects("issue", 12)
	if tr.InputKind != "tick" || !strings.Contains(tr.InputRef, "replayed issues.labeled") {
		t.Errorf("transition %+v", tr)
	}

	// loop:ready on an awaiting-approval issue, added after it got there.
	fx.seed("issue", 20, 0, "awaiting-approval")
	fx.now = fx.now.Add(time.Minute)
	fx.gh.labelBy(20, loop.LabelReady, human)
	fx.tick()
	if got := fx.state("issue", 20); got != "unstaffed" {
		trs, _ := fx.store.Transitions(fx.ctx, fx.item("issue", 20).ID)
		t.Errorf("#20 %q; want it approved: %+v", got, trs)
	}
}

func TestTickReplaysMissedMergeAndDeploy(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "merging")
	reviewRun(t, fx, pr.ID, head)
	p := fx.gh.openPR(13, 12)
	p.State, p.Merged, p.MergeSHA = "closed", true, mergeSHA
	fx.tick()
	if got := fx.state("pr", 13); got != "merged" {
		t.Fatalf("state %q; want merged", got)
	}

	// A run named like the deploy but from another file proves nothing.
	fake := github.WorkflowRun{ID: 1, Name: "deploy-dev", Path: ".github/workflows/other.yml", HeadSHA: mergeSHA,
		HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success"}
	fake.HeadRepository.ID, fake.Repository.ID = repoGHID, repoGHID
	fx.gh.wfRuns[mergeSHA] = []github.WorkflowRun{fake}
	fx.tick()
	if got := fx.state("pr", 13); got != "merged" {
		t.Fatalf("state %q after a spoofed name; want merged", got)
	}

	real := fake
	real.ID, real.Path, real.Name = 2, ".github/workflows/deploy-dev.yml", "Deploy"
	fx.gh.wfRuns[mergeSHA] = append(fx.gh.wfRuns[mergeSHA], real)
	fx.tick()
	if got := fx.state("pr", 13); got != "validating" {
		t.Fatalf("state %q; want validating", got)
	}
	// The real webhook arriving late is not a second merge.
	w := fx.deliver("pull_request", "closed", `"number":13,"pull_request":{"number":13,"merged":true,"head":{"sha":"`+head+`"}},"sender":{"id":1}`)
	if got := fx.state("pr", 13); got != "validating" {
		t.Errorf("late merge webhook moved the PR to %q (%s)", got, w.Result)
	}
}

// A prod deploy chuck dispatched runs at the branch tip, which is past the
// merge once anything else lands. The run is matched by the sha its
// run-name names and by being newer than the promotion.
func TestDispatchedDeployMatchedByRunName(t *testing.T) {
	const tip = "4444444444444444444444444444444444444444"
	run := func(id int64, title, conclusion string, created time.Time) github.WorkflowRun {
		r := github.WorkflowRun{ID: id, Name: "Deploy prod", Path: ".github/workflows/deploy-prod.yml", HeadSHA: tip,
			HeadBranch: "main", Event: "workflow_dispatch", Status: "completed", Conclusion: conclusion,
			DisplayTitle: title, CreatedAt: created}
		r.HeadRepository.ID, r.Repository.ID = repoGHID, repoGHID
		return r
	}
	setup := func(t *testing.T) *fixture {
		fx := newFixture(t)
		fx.discover()
		fx.seed("issue", 12, 0, "in-pr")
		fx.seed("pr", 13, 12, "promoting")
		p := fx.gh.openPR(13, 12)
		p.State, p.Merged, p.MergeSHA = "closed", true, mergeSHA
		return fx
	}

	t.Run("tick", func(t *testing.T) {
		fx := setup(t)
		fx.gh.dispatchRuns = []github.WorkflowRun{
			run(1, "Deploy "+mergeSHA, "failure", t0.Add(-2*time.Hour)), // a manual run before the promotion
			run(2, "Deploy "+newHead, "success", t0.Add(time.Minute)),   // another sha
			run(3, "Deploy prod", "success", t0.Add(time.Minute)),       // names no sha
		}
		fx.tick()
		if got := fx.state("pr", 13); got != "promoting" {
			t.Fatalf("state %q; no run was for this merge", got)
		}
		fx.gh.dispatchRuns = append(fx.gh.dispatchRuns, run(4, "Deploy "+mergeSHA, "success", t0.Add(time.Minute)))
		fx.tick()
		if got := fx.state("pr", 13); got != "done" {
			t.Fatalf("state %q; want done from the dispatched run whose head is %s", got, short(tip))
		}
	})

	t.Run("webhook", func(t *testing.T) {
		fx := setup(t)
		body := func(title string) string {
			return `"workflow_run":{"id":5,"path":".github/workflows/deploy-prod.yml","head_sha":"` + tip +
				`","head_branch":"main","event":"workflow_dispatch","status":"completed","conclusion":"success","display_title":"` + title +
				`","created_at":"` + t0.Add(time.Minute).Format(time.RFC3339) + `","head_repository":{"id":500},"repository":{"id":500}},"sender":{"id":1}`
		}
		if w := fx.deliver("workflow_run", "completed", body("Deploy prod")); fx.state("pr", 13) != "promoting" {
			t.Fatalf("a run naming no sha moved the PR (%s)", w.Result)
		}
		if w := fx.deliver("workflow_run", "completed", body("Deploy "+mergeSHA)); fx.state("pr", 13) != "done" {
			t.Fatalf("state %q; want done (%s)", fx.state("pr", 13), w.Result)
		}
	})
}

// An approval label left from an earlier visit to awaiting-merge approved
// an earlier head. Replaying it against the head now reviewed would turn
// chuck/loop green on a head no human approved.
func TestTickIgnoresStaleApprovalLabel(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	p := fx.gh.openPR(13, 12)
	fx.gh.files[13] = []github.File{{Name: "db/migrations/0002.sql"}}
	// A human approves head X.
	fx.gh.labelBy(13, loop.LabelApproveMerge, human)

	// The head moves to Y, Y is reviewed, and the PR is held again.
	fx.now = fx.now.Add(20 * time.Minute)
	p.Head.SHA = newHead
	pr := fx.seed("pr", 13, 12, "awaiting-merge")
	reviewRun(t, fx, pr.ID, newHead)
	fx.gh.statuses[newHead] = []github.Status{{State: "pending", Context: github.StatusContext, Creator: github.User{ID: bot}}}
	fx.tick()
	if slices.Contains(fx.gh.setStatus, newHead+" success") {
		t.Fatal("a label added before the PR reached awaiting-merge approved the new head")
	}

	// A label added now approves Y.
	fx.gh.labelBy(13, loop.LabelApproveMerge, human)
	fx.tick()
	if !slices.Contains(fx.gh.setStatus, newHead+" success") {
		t.Errorf("statuses %v; want %s success from the new label", fx.gh.setStatus, short(newHead))
	}
}

func TestFactsFailingThreeTicksEscalate(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	fx.seed("pr", 13, 12, "awaiting-merge")
	fx.gh.openPR(13, 12)
	fx.gh.setFail("PullRequest", errBoom)
	for i := 0; i < EscalateAfter-1; i++ {
		fx.tick()
	}
	if got := fx.state("pr", 13); got != "awaiting-merge" {
		t.Fatalf("escalated early: %q", got)
	}
	fx.tick()
	if got := fx.state("pr", 13); got != "needs-human" {
		t.Fatalf("state %q after %d failing ticks", got, EscalateAfter)
	}
}

func TestStaleItemEscalatesOnTheTick(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	fx.now = fx.now.Add(7 * time.Hour)
	fx.tick()
	if got := fx.state("pr", 13); got != "needs-human" {
		t.Errorf("state %q; want a stale escalation", got)
	}
}

func TestTickStartsReadyIntoFreeSlot(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "ready")
	fx.tick()
	// The fixture's loop.json names no builder: the issue waits unstaffed
	// and nothing launches.
	if got := fx.state("issue", 12); got != "unstaffed" {
		t.Fatalf("state %q; want unstaffed", got)
	}
	if len(fx.lnch.launched) != 0 {
		t.Errorf("launched %v", fx.lnch.launched)
	}
}

// Issue #73: with builders named, a ready item is assigned only to a
// builder whose permissions chuck has read. Until doctor can read them the
// item waits in ready (#168), and nothing launches either way.
func TestTickNeverAssignsAnUncheckedBuilder(t *testing.T) {
	fx := newFixture(t)
	fx.e.Builders = []config.Builder{{Name: "tinker", AppID: 1, BotID: 2, BranchPrefix: "tinker/"}}
	fx.gh.loopJSON = strings.Replace(validLoop, `"default_branch": "main",`, `"default_branch": "main", "builders": ["tinker"],`, 1)
	fx.discover()
	fx.seed("issue", 12, 0, "unstaffed")
	fx.tick()
	if got := fx.state("issue", 12); got != "ready" {
		trs, _ := fx.store.Transitions(fx.ctx, fx.item("issue", 12).ID)
		t.Fatalf("state %q; want ready: %+v", got, trs)
	}
	if got := fx.doctorRow("builder tinker"); got.Status != "miss" || !strings.Contains(got.Detail, "bot user 2") {
		t.Errorf("doctor's builder row %+v; want a miss naming its bot user", got)
	}
	if b := fx.item("issue", 12).Builder; b != "" {
		t.Errorf("builder %q recorded for a refused assignment", b)
	}
	if len(fx.lnch.launched) != 0 {
		t.Errorf("launched %v", fx.lnch.launched)
	}
}

func TestLabelDriftRepaired(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "awaiting-approval")
	fx.gh.issue(12).labels = []string{"loop:intake", "bug"}
	fx.tick()
	if got := fx.gh.issue(12).labels; !slices.Equal(got, []string{"bug", "loop:awaiting-approval"}) {
		t.Errorf("labels %v", got)
	}

	// An approval label outlives its state only as a stale approval.
	fx.gh.openPR(13, 12)
	fx.seed("pr", 13, 12, "review")
	fx.gh.issue(13).labels = []string{"loop:approve-merge", "loop:approve-prod", "loop:review"}
	fx.tick()
	if got := fx.gh.issue(13).labels; !slices.Equal(got, []string{"loop:review"}) {
		t.Errorf("labels %v; want the approvals removed outside their states", got)
	}
}

func TestLoopStatusOnlyFromChucksBot(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.gh.openPR(13, 12)
	fx.gh.statuses[head] = []github.Status{
		{State: "success", Context: github.StatusContext, Creator: github.User{ID: stranger}}, // newest, forged
		{State: "pending", Context: github.StatusContext, Creator: github.User{ID: bot}},
		{State: "success", Context: "ci", Creator: github.User{ID: 1}},
		{State: "failure", Context: "ci", Creator: github.User{ID: 1}}, // older; superseded
	}
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	p, err := fx.e.prFacts(fx.ctx, rc, 13, 12)
	if err != nil {
		t.Fatal(err)
	}
	if p.LoopStatus != "pending" {
		t.Errorf("LoopStatus %q; a status set by another account must not count", p.LoopStatus)
	}
	if p.ChecksFailed {
		t.Error("an older, superseded failure counted")
	}
	// A fork PR at the same sha can add a failed run; that fails closed.
	fx.gh.runs[head] = []github.CheckRun{{Name: "fork ci", Status: "completed", Conclusion: "failure"}}
	if p, _ := fx.e.prFacts(fx.ctx, rc, 13, 12); !p.ChecksFailed {
		t.Error("a failed check run did not count")
	}
}

func TestMentionIgnoresForgedMarker(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	rc, _ := fx.e.openRepo(fx.ctx, fx.repo)
	ef := loop.Effect{Kind: loop.EffectMention, Item: loop.Key{Kind: "issue", Number: 12}, State: loop.StateNeedsHuman,
		Text: "ask @someone <!-- loop-verdict transition=1 effect=0 -->"}
	fx.gh.issue(12).comments = []github.IssueComment{{ID: 1, Body: github.MarkerText("transition=5 effect=1"), User: github.User{ID: stranger}}}
	if o := fx.e.mention(fx.ctx, rc, ef, 5, 1); o.status != statusOK || o.detail != "posted" {
		t.Fatalf("outcome %+v; a stranger's marker must not suppress the mention", o)
	}
	cs := fx.gh.issue(12).comments
	body := cs[len(cs)-1].Body
	if strings.Contains(body, "@someone") || strings.Contains(body, "<!-- loop-verdict transition=1") {
		t.Errorf("worker text not defused: %q", body)
	}
	if o := fx.e.mention(fx.ctx, rc, ef, 5, 1); o.detail != "already posted" {
		t.Errorf("second mention: %+v", o)
	}
}

func TestTooManyFilesFailsClosed(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.gh.openPR(13, 12)
	rc, _ := fx.e.openRepo(fx.ctx, fx.repo)
	fx.gh.setFail("PRFiles", fmt.Errorf("PR #13: %w", github.ErrTooManyFiles))
	p, err := fx.e.prFacts(fx.ctx, rc, 13, 12)
	if err != nil || !p.TooManyFiles {
		t.Fatalf("prFacts = %+v, %v; want TooManyFiles, no error", p, err)
	}
}

func TestWebhookRetriedOnTheTickThenGivenUp(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	fx.gh.setFail("PullRequest", errBoom)
	body := `"number":13,"pull_request":{"number":13,"merged":false,"head":{"sha":"` + newHead + `"}},"sender":{"id":40615752}`
	w := fx.deliver("pull_request", "synchronize", body)
	if !w.HandledAt.IsZero() {
		t.Fatalf("a delivery whose facts failed was marked handled: %q", w.Result)
	}
	// A second delivery behind it waits, so the two are not reordered.
	w2 := fx.deliver("pull_request", "closed", `"number":13,"pull_request":{"number":13,"merged":false,"head":{"sha":"`+newHead+`"}},"sender":{"id":1}`)
	if !w2.HandledAt.IsZero() {
		t.Fatal("a later delivery jumped the queue")
	}
	for i := 0; i < EscalateAfter; i++ {
		fx.tick()
	}
	got, _ := fx.store.WebhookByID(fx.ctx, w.ID)
	if got.HandledAt.IsZero() || !strings.Contains(got.Result, "gave up") {
		t.Errorf("after %d ticks: %q", EscalateAfter, got.Result)
	}
}

func TestCancelRunEndsTheRunWithTheVerdict(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "review")
	fx.gh.openPR(13, 12)
	run := openRun(t, fx, pr.ID, "review")

	if res, err := fx.e.Act(fx.ctx, fx.repo.ID, "pr", 13, loop.DashboardInput{Action: loop.ActionCancelRun, Actor: "mallory", ActorID: stranger}); err != nil || len(res.Changes) != 0 {
		t.Fatalf("a non-human's cancel: %v, %v", res, err)
	}
	if r, _ := fx.store.RunByID(fx.ctx, run.ID); r.Status != "running" {
		t.Fatalf("a refused cancel ended the run: %s", r.Status)
	}
	if _, err := fx.e.Act(fx.ctx, fx.repo.ID, "pr", 13, loop.DashboardInput{Action: loop.ActionCancelRun, Actor: "cwinters8", ActorID: human}); err != nil {
		t.Fatal(err)
	}
	if r, _ := fx.store.RunByID(fx.ctx, run.ID); r.Status != "cancelled" {
		t.Errorf("run %s; want cancelled", r.Status)
	}
	if got := fx.state("pr", 13); got != "needs-human" {
		t.Errorf("state %q", got)
	}
	if !slices.Equal(fx.lnch.destroyed, []int64{run.ID}) {
		t.Errorf("destroyed %v", fx.lnch.destroyed)
	}
}

func TestTitleSHA(t *testing.T) {
	for title, want := range map[string]string{
		"Deploy " + mergeSHA:                      mergeSHA,
		"deploy-prod (" + mergeSHA + ")":          mergeSHA,
		mergeSHA + " again " + mergeSHA:           mergeSHA,
		"Deploy " + mergeSHA + " over " + newHead: "",
		"Deploy prod":                             "",
		"Deploy " + mergeSHA[:39]:                 "",
		"Deploy ABCDEF" + mergeSHA[6:]:            "", // upper case is not a sha GitHub prints
	} {
		if got := titleSHA(title); got != want {
			t.Errorf("titleSHA(%q) = %q; want %q", title, got, want)
		}
	}
}

func TestOpenIssuesReadsTheRepoAndCommitsNothing(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.gh.issue(3)
	fx.gh.issue(9)
	before, err := fx.store.Items(fx.ctx, fx.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	is, more, err := fx.e.OpenIssues(fx.ctx, fx.repo)
	if err != nil || more || len(is) != 2 || is[0].Number != 9 || is[1].Number != 3 {
		t.Fatalf("OpenIssues = %+v, %v, %v", is, more, err)
	}
	after, err := fx.store.Items(fx.ctx, fx.repo.ID)
	if err != nil || len(after) != len(before) {
		t.Fatalf("items changed: %d then %d, %v", len(before), len(after), err)
	}
	fx.gh.setFail("OpenIssues", errors.New("boom"))
	if _, _, err := fx.e.OpenIssues(fx.ctx, fx.repo); err == nil {
		t.Fatal("a failing read returned no error")
	}
}

// Issue #73: a loop.json may name only builders config/chuck.yaml lists.
func TestLoopJSONNamingAnUnknownBuilderIsOff(t *testing.T) {
	fx := newFixture(t)
	fx.e.Builders = []config.Builder{{Name: "tinker", AppID: 1, BotID: 2, BranchPrefix: "tinker/"}}
	withBuilders := func(names string) string {
		return strings.Replace(validLoop, `"default_branch": "main",`, `"default_branch": "main", "builders": `+names+`,`, 1)
	}
	fx.gh.loopJSON = withBuilders(`["ghost"]`)
	fx.discover()
	if fx.repo.Enabled {
		t.Fatal("enabled with a builder chuck.yaml does not list")
	}
	if fx.repo.ConfigJSON == "" {
		t.Error("the invalid config is not recorded for the dashboard")
	}
	fx.gh.loopJSON, fx.gh.loopSHA = withBuilders(`["tinker"]`), "blob2"
	fx.tick()
	if r, _ := fx.store.RepoByName(fx.ctx, "showmethebots", "demos"); !r.Enabled {
		t.Error("not enabled with a listed builder")
	}
}

// #169: an issue closed on GitHub before it is approved leaves the loop,
// and a person reopening it starts intake again.
func TestAClosedIssueLeavesTheLoopAndAReopenStartsItAgain(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "awaiting-approval")
	issue := func(sender int64) string {
		return fmt.Sprintf(`"issue":{"number":12,"title":"t"},"sender":{"id":%d,"login":"x"}`, sender)
	}
	if w := fx.deliver("issues", "closed", issue(stranger)); !strings.Contains(w.Result, "issue#12 → closed") {
		t.Fatalf("close: %q", w.Result)
	}
	if got := fx.state("issue", 12); got != "closed" {
		t.Fatalf("state %q; want closed", got)
	}
	if w := fx.deliver("issues", "reopened", issue(stranger)); !strings.Contains(w.Result, "non-human") {
		t.Errorf("a stranger's reopen: %q", w.Result)
	}
	if w := fx.deliver("issues", "reopened", issue(human)); !strings.Contains(w.Result, "issue#12 → intake") {
		t.Fatalf("reopen: %q", w.Result)
	}
	if !slices.Equal(fx.lnch.launched, []string{"issue#12:intake"}) {
		t.Errorf("launched %v", fx.lnch.launched)
	}
}
