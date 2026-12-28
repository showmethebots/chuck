package engine

import (
	"fmt"
	"testing"

	"github.com/showmethebots/chuck/internal/memory"
)

func TestTitleStoredOnCreate(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.gh.issue(5).title = "Add a thing"
	fx.gh.issue(5).body = "- [ ] AC-1: one\n- [ ] AC-2: two"
	fx.gh.labelBy(5, "loop:intake", human)
	fx.tick()
	if got := fx.item(memory.KindIssue, 5).CriteriaCount; got != 2 {
		t.Errorf("criteria count = %d", got)
	}
	if got := fx.item(memory.KindIssue, 5).Title; got != "Add a thing" {
		t.Errorf("title = %q", got)
	}
}

func TestTitleBackfilledAndKeptCurrentByTheTick(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 5, 0, "done")
	fx.seed(memory.KindIssue, 6, 0, "awaiting-approval")
	fx.gh.issue(5).title = "Old work"
	fx.gh.issue(6).title = "Waiting"
	fx.tick()
	if a, b := fx.item(memory.KindIssue, 5).Title, fx.item(memory.KindIssue, 6).Title; a != "Old work" || b != "Waiting" {
		t.Fatalf("titles = %q, %q", a, b)
	}
	// Only the item still waiting on a person is read again.
	fx.gh.issue(5).title = "Old work, renamed"
	fx.gh.issue(6).title = "Waiting, renamed"
	fx.tick()
	if a, b := fx.item(memory.KindIssue, 5).Title, fx.item(memory.KindIssue, 6).Title; a != "Old work" || b != "Waiting, renamed" {
		t.Errorf("titles = %q, %q", a, b)
	}
}

func TestTitleFollowsAnEdit(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 5, 0, "awaiting-approval")
	fx.seed(memory.KindPR, 6, 5, "review")
	edit := func(event, field string, n int, title string) {
		// GitHub puts a top-level number on pull_request deliveries.
		extra := ""
		if event == "pull_request" {
			extra = fmt.Sprintf(`"number":%d,`, n)
		}
		body := "- [ ] AC-1: one\n- [ ] AC-2: two\n- [ ] AC-3: three\n  Supersedes: #3 AC-2"
		fx.deliver(event, "edited", extra+fmt.Sprintf(`%q:{"number":%d,"title":%q,"body":%q},"sender":{"id":%d}`, field, n, title, body, human))
	}
	edit("issues", "issue", 5, "New issue title")
	edit("pull_request", "pull_request", 6, "New PR title")
	edit("issues", "issue", 99, "Not in the loop")
	if got := fx.item(memory.KindIssue, 5).Title; got != "New issue title" {
		t.Errorf("issue title = %q", got)
	}
	if got := fx.item(memory.KindIssue, 5).Superseded; got != "#3 AC-2" {
		t.Errorf("superseded = %q", got)
	}
	if got := fx.item(memory.KindIssue, 5).CriteriaCount; got != 3 {
		t.Errorf("criteria count = %d", got)
	}
	if got := fx.item(memory.KindPR, 6).Title; got != "New PR title" {
		t.Errorf("PR title = %q", got)
	}
}

func TestTitleRereadsTakeTurns(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	last := titleReads + 10
	for n := 1; n <= last; n++ {
		it := fx.seed(memory.KindIssue, n, 0, "awaiting-approval")
		if err := fx.store.SetItemText(fx.ctx, it.ID, "old", 0, ""); err != nil {
			t.Fatal(err)
		}
		fx.gh.issue(n).title = "new"
	}
	read := func() (count int) {
		for n := 1; n <= last; n++ {
			if fx.item(memory.KindIssue, n).Title == "new" {
				count++
			}
		}
		return count
	}
	fx.tick()
	if got := read(); got != titleReads {
		t.Fatalf("read on the first tick = %d", got)
	}
	fx.tick()
	if got := read(); got != last {
		t.Errorf("read after the second tick = %d", got)
	}
}

func TestTitleBackfillsThatFailGoLast(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	last := titleReads + 10
	for n := 1; n <= last; n++ {
		fx.seed(memory.KindIssue, n, 0, "done")
		fx.gh.issue(n).title = "found"
		fx.gh.issue(n).missing = n <= titleReads
	}
	read := func() (count int) {
		for n := titleReads + 1; n <= last; n++ {
			if fx.item(memory.KindIssue, n).Title == "found" {
				count++
			}
		}
		return count
	}
	fx.tick()
	if got := read(); got != 0 {
		t.Fatalf("read on the first tick = %d", got)
	}
	fx.tick()
	if got := read(); got != last-titleReads {
		t.Errorf("read after the second tick = %d", got)
	}
}

// A PR waiting on a person keeps its description and size current for its
// card (#185); a PR not waiting is not read again.
func TestPRTextKeptForItsCard(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 5, 0, "in-pr")
	fx.seed(memory.KindPR, 6, 5, "awaiting-merge")
	pr := fx.gh.openPR(6, 5)
	pr.Title, pr.Body = "Do the thing (#5)", "## What changed\n\n- a thing"
	pr.Additions, pr.Deletions, pr.ChangedFiles, pr.Commits = 40, 2, 3, 1
	fx.tick()
	got := fx.item(memory.KindPR, 6)
	if got.Title != "Do the thing (#5)" || got.PR != (memory.PRText{Body: "## What changed\n\n- a thing", Additions: 40, Deletions: 2, Files: 3, Commits: 1}) {
		t.Fatalf("PR = %q %+v", got.Title, got.PR)
	}
	pr.Body, pr.Additions = "longer", 41
	fx.tick()
	if got := fx.item(memory.KindPR, 6).PR; got.Body != "longer" || got.Additions != 41 {
		t.Errorf("not reread: %+v", got)
	}
}
