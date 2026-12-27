package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// conflictFixture is a builder repo with auto-merge on, issue 12 in-pr
// and its PR 13, Tinker's, seeded in state.
func conflictFixture(t *testing.T, state string) (*fixture, *github.PR) {
	t.Helper()
	fx := builderFixture(t, map[string]string{"contents": "write", "pull_requests": "write"})
	fx.gh.loopJSON = strings.Replace(fx.gh.loopJSON, `"auto_advance": true,`, `"auto_advance": true, "auto_merge": true,`, 1)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{
		New: &memory.Item{RepoID: fx.repo.ID, Kind: "pr", Number: 13, IssueNumber: 12},
		To:  state, Builder: "tinker", InputKind: "dashboard", Actor: "test",
	}); err != nil {
		t.Fatal(err)
	}
	p := fx.gh.openPR(13, 12)
	p.Head.Ref = "tinker/12"
	return fx, p
}

func conflict(p *github.PR, mergeable *bool, state string) {
	p.Mergeable, p.MergeableState = mergeable, state
}

func ptrBool(b bool) *bool { return &b }

func conflictComments(fx *fixture, n int) []string {
	fx.gh.mu.Lock()
	defer fx.gh.mu.Unlock()
	var out []string
	for _, c := range fx.gh.issue(n).comments {
		if strings.Contains(c.Body, "conflicts with its base branch") && strings.Contains(c.Body, "`builder:tinker`") {
			out = append(out, c.Body)
		}
	}
	return out
}

// AC-1, AC-4: a PR chuck approved and set to merge that then conflicts
// with main goes back to its builder on the next tick: approval withdrawn
// on the approved head, auto-merge off, a draft, and one comment, never a
// second one on a later tick.
func TestConflictInMergingGoesBackToTheBuilder(t *testing.T) {
	fx, p := conflictFixture(t, "review")
	run := openRun(t, fx, fx.item("pr", 13).ID, "review")
	v := postedClean(fx, 13, "### PR review\n\nNo issues found at "+head+". Ran: code-review, security-review.\n")
	if res, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, cleanReviewEnd); err != nil {
		t.Fatal(err)
	} else if got := fx.state("pr", 13); got != "merging" {
		t.Fatalf("state %q (%s); want merging", got, res.Reason)
	}

	conflict(p, ptrBool(false), "dirty")
	fx.tick()
	if got := fx.state("pr", 13); got != "changes-requested" {
		t.Fatalf("state %q (%s); want changes-requested", got, lastReason(t, fx, "pr", 13))
	}
	if r := lastReason(t, fx, "pr", 13); !strings.Contains(r, "conflicts with its base branch main at 1111111") {
		t.Errorf("reason %q", r)
	}
	if p.AutoMerge != nil || !p.Draft {
		t.Errorf("auto-merge %v, draft %v; want off and a draft", p.AutoMerge != nil, p.Draft)
	}
	if last := fx.gh.setStatus[len(fx.gh.setStatus)-1]; last != head+" failure" {
		t.Errorf("statuses %v; want the approval withdrawn on the approved head", fx.gh.setStatus)
	}
	cs := conflictComments(fx, 13)
	if len(cs) != 1 {
		t.Fatalf("conflict comments %d; want 1", len(cs))
	}
	if !strings.Contains(cs[0], "`main` at `1111111`") || !strings.Contains(cs[0], "mark the pull request ready for review again") ||
		!strings.Contains(cs[0], "withdrew its approval") {
		t.Errorf("comment %q", cs[0])
	}

	fx.tick()
	fx.tick()
	if n := len(conflictComments(fx, 13)); n != 1 || fx.state("pr", 13) != "changes-requested" {
		t.Errorf("after more ticks: %d comments, state %q", n, fx.state("pr", 13))
	}
}

// AC-6, AC-7: unknown and every state a merge of the base would not fix
// leave the PR as it was.
func TestNoConflictLeavesThePR(t *testing.T) {
	for _, c := range []struct {
		name      string
		mergeable *bool
		state     string
	}{
		{"unknown", nil, ""},
		{"unknown, dirty", nil, "dirty"},
		{"blocked", ptrBool(true), "blocked"},
		{"behind", ptrBool(true), "behind"},
		{"unstable", ptrBool(true), "unstable"},
		{"clean", ptrBool(true), "clean"},
		{"not mergeable, but not dirty", ptrBool(false), "blocked"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx, p := conflictFixture(t, "awaiting-merge")
			conflict(p, c.mergeable, c.state)
			fx.tick()
			if got := fx.state("pr", 13); got != "awaiting-merge" {
				t.Errorf("state %q (%s)", got, lastReason(t, fx, "pr", 13))
			}
			if p.Draft || len(conflictComments(fx, 13)) != 0 {
				t.Errorf("draft %v, %d comments", p.Draft, len(conflictComments(fx, 13)))
			}
		})
	}
}

// AC-6: unknown first, a conflict on a later read.
func TestUnknownThenConflict(t *testing.T) {
	fx, p := conflictFixture(t, "awaiting-merge")
	fx.tick()
	if got := fx.state("pr", 13); got != "awaiting-merge" {
		t.Fatalf("state %q", got)
	}
	conflict(p, ptrBool(false), "dirty")
	fx.tick()
	if got := fx.state("pr", 13); got != "changes-requested" {
		t.Fatalf("state %q (%s); want changes-requested", got, lastReason(t, fx, "pr", 13))
	}
}

// AC-8: a merge into the default branch checks the loop's PRs at once,
// without waiting for the tick.
func TestMergeIntoMainChecksAtOnce(t *testing.T) {
	fx, p := conflictFixture(t, "awaiting-merge")
	conflict(p, ptrBool(false), "dirty")
	other := fx.gh.openPR(20, 19)
	other.State, other.Merged, other.MergeSHA = "closed", true, mergeSHA
	fx.deliver("pull_request", "closed", `"number":20,"pull_request":{"number":20,"merged":true,"head":{"sha":"`+head+
		`"},"base":{"ref":"main"}},"sender":{"id":1}`)
	if got := fx.state("pr", 13); got != "changes-requested" {
		t.Fatalf("state %q; want changes-requested right after the merge", got)
	}
	if n := len(conflictComments(fx, 13)); n != 1 {
		t.Errorf("conflict comments %d; want 1", n)
	}
}

// A merge into another branch does not check.
func TestMergeIntoAnotherBranchDoesNotCheck(t *testing.T) {
	fx, p := conflictFixture(t, "awaiting-merge")
	conflict(p, ptrBool(false), "dirty")
	other := fx.gh.openPR(20, 19)
	other.State, other.Merged, other.MergeSHA = "closed", true, mergeSHA
	fx.deliver("pull_request", "closed", `"number":20,"pull_request":{"number":20,"merged":true,"head":{"sha":"`+head+
		`"},"base":{"ref":"feature"}},"sender":{"id":1}`)
	if got := fx.state("pr", 13); got != "awaiting-merge" {
		t.Fatalf("state %q; want awaiting-merge until the tick", got)
	}
}

// AC-5: with no builder, a human.
func TestConflictWithNoBuilderGoesToAHuman(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	fx.seed("pr", 13, 12, "awaiting-merge")
	p := fx.gh.openPR(13, 12)
	conflict(p, ptrBool(false), "dirty")
	fx.tick()
	if got := fx.state("pr", 13); got != "needs-human" {
		t.Fatalf("state %q; want needs-human", got)
	}
	var mention string
	for _, c := range fx.gh.issue(13).comments {
		if strings.Contains(c.Body, "this is now **needs-human**") {
			mention = c.Body
		}
	}
	if !strings.Contains(mention, "conflicts with its base branch main") {
		t.Errorf("mention %q", mention)
	}
}

// AC-3: in review, the open run is destroyed and its late verdict does
// nothing.
func TestConflictInReviewEndsTheRun(t *testing.T) {
	fx, p := conflictFixture(t, "review")
	run := openRun(t, fx, fx.item("pr", 13).ID, "review")
	conflict(p, ptrBool(false), "dirty")
	fx.tick()
	if got := fx.state("pr", 13); got != "changes-requested" {
		t.Fatalf("state %q (%s); want changes-requested", got, lastReason(t, fx, "pr", 13))
	}
	if !p.Draft {
		t.Error("not a draft")
	}
	// Nothing was approved in review, so the comment says no approval
	// was withdrawn.
	if cs := conflictComments(fx, 13); len(cs) != 1 || strings.Contains(cs[0], "approval was") ||
		strings.Contains(cs[0], "withdrew") || !strings.Contains(cs[0], "chuck sent it back.") {
		t.Errorf("review send-back comments %q", cs)
	}
	if !containsRun(fx.lnch.destroyed, run.ID) {
		t.Errorf("destroyed %v; want run %d", fx.lnch.destroyed, run.ID)
	}
	v := postedClean(fx, 13, "### PR review\n\nNo issues found at "+head+".\n")
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: v}, cleanReviewEnd); err != nil && !errors.Is(err, memory.ErrStale) {
		t.Fatal(err)
	}
	if got := fx.state("pr", 13); got != "changes-requested" {
		t.Errorf("late verdict moved the PR to %q", got)
	}
}

func containsRun(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
