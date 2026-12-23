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
		body := "- [ ] AC-1: one\n- [ ] AC-2: two\n- [ ] AC-3: three"
		fx.deliver(event, "edited", extra+fmt.Sprintf(`%q:{"number":%d,"title":%q,"body":%q},"sender":{"id":%d}`, field, n, title, body, human))
	}
	edit("issues", "issue", 5, "New issue title")
	edit("pull_request", "pull_request", 6, "New PR title")
	edit("issues", "issue", 99, "Not in the loop")
	if got := fx.item(memory.KindIssue, 5).Title; got != "New issue title" {
		t.Errorf("issue title = %q", got)
	}
	if got := fx.item(memory.KindIssue, 5).CriteriaCount; got != 3 {
		t.Errorf("criteria count = %d", got)
	}
	if got := fx.item(memory.KindPR, 6).Title; got != "New PR title" {
		t.Errorf("PR title = %q", got)
	}
}
