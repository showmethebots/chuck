package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

const tinkerBot = int64(42)

// handoffFixture has issue #12 building with tinker, and tinker's PR #13
// on tinker/12-thing closing it.
func handoffFixture(t *testing.T) (*fixture, *github.PR) {
	t.Helper()
	fx := builderFixture(t, map[string]string{"contents": "write", "pull_requests": "write", "issues": "write"})
	if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{
		New: &memory.Item{RepoID: fx.repo.ID, Kind: "issue", Number: 12},
		To:  "building", InputKind: "dashboard", Actor: "test", Builder: "tinker",
	}); err != nil {
		t.Fatal(err)
	}
	pr := fx.gh.openPR(13, 12)
	pr.User = github.User{ID: tinkerBot, Login: "tinker-minion[bot]", Type: "Bot"}
	pr.Head.Ref, pr.Base.Ref = "tinker/12-thing", "main"
	pr.Head.Repo, pr.Base.Repo = &github.RepoRef{ID: repoGHID}, &github.RepoRef{ID: repoGHID}
	return fx, pr
}

func prEvent(n int, sender int64, draft bool) string {
	return fmt.Sprintf(`"number":%d,"pull_request":{"number":%d,"draft":%t,"head":{"sha":%q},"base":{"ref":"main"}},"sender":{"id":%d,"login":"x"}`,
		n, n, draft, head, sender)
}

func TestReadyForReviewHandsOff(t *testing.T) {
	fx, _ := handoffFixture(t)
	w := fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	if !strings.Contains(w.Result, "issue#12 → in-pr") || !strings.Contains(w.Result, "pr#13 → review") {
		t.Fatalf("webhook result %q", w.Result)
	}
	p := fx.item("pr", 13)
	if p.State != "review" || p.IssueNumber != 12 || p.Builder != "tinker" {
		t.Errorf("PR item %+v", p)
	}
	if got := fx.state("issue", 12); got != "in-pr" {
		t.Errorf("issue %q; want in-pr", got)
	}
	if !slices.Equal(fx.lnch.launched, []string{"pr#13:review"}) {
		t.Errorf("launched %v", fx.lnch.launched)
	}
	// A repeat delivery changes nothing.
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	if len(fx.lnch.launched) != 1 {
		t.Errorf("launched again: %v", fx.lnch.launched)
	}
}

func TestHandoffNotTakenFromOthers(t *testing.T) {
	cases := []struct {
		name   string
		action string
		sender int64
		draft  bool
		setup  func(*fixture, *github.PR)
		want   string
	}{
		{"human sender", "ready_for_review", human, false, nil, "not sent by a builder"},
		{"stranger", "opened", stranger, false, nil, "not sent by a builder"},
		{"draft", "opened", tinkerBot, true, nil, "opened as a draft"},
		{"fork", "ready_for_review", tinkerBot, false, func(_ *fixture, p *github.PR) { p.Head.Repo = &github.RepoRef{ID: 999} }, "fork"},
		{"deleted head repo", "ready_for_review", tinkerBot, false, func(_ *fixture, p *github.PR) { p.Head.Repo = nil }, "fork"},
		{"chuck's branch", "ready_for_review", tinkerBot, false, func(_ *fixture, p *github.PR) { p.Head.Ref = "loop/issue-12" }, "is not under"},
		{"closes nothing in the loop", "ready_for_review", tinkerBot, false, func(_ *fixture, p *github.PR) { p.Body = "Closes #77" }, "closes no issue"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx, pr := handoffFixture(t)
			if c.setup != nil {
				c.setup(fx, pr)
			}
			w := fx.deliver("pull_request", c.action, prEvent(13, c.sender, c.draft))
			if !strings.Contains(w.Result, c.want) {
				t.Errorf("result %q; want %q", w.Result, c.want)
			}
			if got := fx.state("issue", 12); got != "building" {
				t.Errorf("issue %q; want building", got)
			}
			if len(fx.lnch.launched) != 0 {
				t.Errorf("launched %v", fx.lnch.launched)
			}
		})
	}
}

func TestNonBuilderPRCostsNoRead(t *testing.T) {
	fx, _ := handoffFixture(t)
	before := fx.gh.count("PullRequest")
	fx.deliver("pull_request", "opened", prEvent(13, stranger, false))
	if n := fx.gh.count("PullRequest") - before; n != 0 {
		t.Errorf("read the PR %d times for a non-builder", n)
	}
}

func reviewWithFindings(sha string, n int) *loop.Verdict {
	return &loop.Verdict{Review: &loop.ReviewVerdict{Outcome: "posted", Summary: "s", ReviewedSHA: sha,
		CommentURL: "https://x", FindingsCount: n, SkillsNotRun: []string{}}}
}

// TestBuilderRound runs one full round: handoff, a review with findings
// sends the PR back to the builder as a draft, and the builder marking it
// ready again starts the next review.
func TestBuilderRound(t *testing.T) {
	fx, pr := handoffFixture(t)
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	p := fx.item("pr", 13)
	run := openRun(t, fx, p.ID, "review")
	if _, err := fx.e.Verdict(fx.ctx, loop.VerdictInput{RunID: run.ID, Verdict: reviewWithFindings(head, 2)},
		memory.RunEnd{Status: "finished"}); err != nil {
		t.Fatal(err)
	}
	if got := fx.state("pr", 13); got != "changes-requested" {
		t.Fatalf("PR %q; want changes-requested", got)
	}
	if !pr.Draft || fx.gh.count("ConvertToDraft") != 1 {
		t.Errorf("draft %v after %d conversions; want a draft after one", pr.Draft, fx.gh.count("ConvertToDraft"))
	}
	if got := fx.gh.count("SetStatus"); got != 0 {
		t.Errorf("set chuck/loop %d times; a PR with findings gets no status", got)
	}
	if !slices.Equal(fx.lnch.launched, []string{"pr#13:review"}) {
		t.Errorf("launched %v; want only the first review", fx.lnch.launched)
	}
	// Running the effect again leaves the draft alone.
	fx.tick()
	if n := fx.gh.count("ConvertToDraft"); n != 1 {
		t.Errorf("converted %d times", n)
	}

	// Someone else marking it ready does nothing.
	pr.Draft = false
	w := fx.deliver("pull_request", "ready_for_review", prEvent(13, human, false))
	if !strings.Contains(w.Result, "not sent by a builder") || fx.state("pr", 13) != "changes-requested" {
		t.Errorf("human ready: result %q, PR %q", w.Result, fx.state("pr", 13))
	}

	w = fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	if !strings.Contains(w.Result, "pr#13 → review") {
		t.Fatalf("webhook result %q", w.Result)
	}
	if !slices.Equal(fx.lnch.launched, []string{"pr#13:review", "pr#13:review"}) {
		t.Errorf("launched %v; want a second review", fx.lnch.launched)
	}
}

// selfStartFixture is handoffFixture with no issue in the loop, for a
// builder that may start its own work (#89): tinker's PR #13 on
// tinker/12-thing closes issue #12, which chuck has never seen.
func selfStartFixture(t *testing.T, selfStart bool) (*fixture, *github.PR) {
	t.Helper()
	fx := builderFixture(t, map[string]string{"contents": "write", "pull_requests": "write", "issues": "write"})
	fx.e.Builders[0].SelfStart = selfStart
	fx.discover()
	pr := fx.gh.openPR(13, 12)
	fx.gh.issue(12).body = "- [ ] AC-1: it works"
	pr.User = github.User{ID: tinkerBot, Login: "tinker-minion[bot]", Type: "Bot"}
	pr.Head.Ref, pr.Base.Ref = "tinker/12-thing", "main"
	pr.Head.Repo, pr.Base.Repo = &github.RepoRef{ID: repoGHID}, &github.RepoRef{ID: repoGHID}
	return fx, pr
}

func TestSelfStartedPRStartsReview(t *testing.T) {
	fx, _ := selfStartFixture(t, true)
	w := fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	if !strings.Contains(w.Result, "issue#12 → in-pr") || !strings.Contains(w.Result, "pr#13 → review") {
		t.Fatalf("webhook result %q", w.Result)
	}
	p := fx.item("pr", 13)
	if p.State != "review" || p.IssueNumber != 12 || p.Builder != "tinker" {
		t.Errorf("PR item %+v", p)
	}
	if is := fx.item("issue", 12); is.State != "in-pr" || is.Builder != "tinker" {
		t.Errorf("issue item %+v", is)
	}
	if !slices.Equal(fx.lnch.launched, []string{"pr#13:review"}) {
		t.Errorf("launched %v", fx.lnch.launched)
	}
	// A repeat delivery changes nothing.
	fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
	if len(fx.lnch.launched) != 1 {
		t.Errorf("launched again: %v", fx.lnch.launched)
	}
}

func TestSelfStartNeedsTheFlagAnOpenIssueAndOneClaim(t *testing.T) {
	cases := []struct {
		name      string
		selfStart bool
		setup     func(*fixture, *github.PR)
		want      string
	}{
		{"builder without the flag", false, nil, "closes no issue in the loop"},
		{"issue is a pull request", true, func(fx *fixture, _ *github.PR) { fx.gh.issue(12).isPR = true }, "closes no issue in the loop"},
		{"closes two issues", true, func(_ *fixture, p *github.PR) { p.Body = "Closes #12\nCloses #14" }, "closes no issue in the loop"},
		{"closes nothing", true, func(_ *fixture, p *github.PR) { p.Body = "no closing line" }, "closes no issue in the loop"},
		{"no criteria, and the repo validates", true, func(fx *fixture, _ *github.PR) { fx.gh.issue(12).body = "no checklist" }, "has no AC-n criteria for it to check"},
		{"builder not named in loop.json", true, func(fx *fixture, _ *github.PR) {
			fx.gh.loopJSON = validLoop
			fx.discover()
		}, "closes no issue in the loop"},
		{"App holds a forbidden permission", true, func(fx *fixture, _ *github.PR) {
			fx.gh.apps["tinker-minion"].Permissions["statuses"] = "write"
		}, "its App holds statuses: write"},
		{"issue does not exist", true, func(fx *fixture, _ *github.PR) { fx.gh.issue(12).missing = true }, "closes no issue in the loop"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx, pr := selfStartFixture(t, c.selfStart)
			if c.setup != nil {
				c.setup(fx, pr)
			}
			w := fx.deliver("pull_request", "ready_for_review", prEvent(13, tinkerBot, false))
			if !strings.Contains(w.Result, c.want) {
				t.Errorf("result %q; want %q", w.Result, c.want)
			}
			if fx.hasItem("pr", 13) || fx.hasItem("issue", 12) || len(fx.lnch.launched) != 0 {
				t.Errorf("an item entered the loop; launched %v", fx.lnch.launched)
			}
		})
	}
}
