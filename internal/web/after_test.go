package web

import (
	"context"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/memory"
)

// #176: the dashboard says which issues an approved one waits for, and
// leaves out one whose PR the loop has merged.
func TestDashboardSaysWhatAnIssueWaitsFor(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	ctx := context.Background()
	rp, err := f.store.RepoByName(ctx, "showmethebots", "demos")
	if err != nil {
		t.Fatal(err)
	}
	body := "Depends on: #5, #21, #23\n\n- [ ] AC-1: x"
	if _, err := f.store.Commit(ctx, f.clock(),
		memory.Change{New: &memory.Item{RepoID: rp.ID, Kind: memory.KindIssue, Number: 21, Title: "Shipped"}, To: "in-pr", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: rp.ID, Kind: memory.KindPR, Number: 22, IssueNumber: 21}, To: "validating", InputKind: "tick", Actor: "chuck"},
	); err != nil {
		t.Fatal(err)
	}
	c, err := f.store.Commit(ctx, f.clock(),
		memory.Change{New: &memory.Item{RepoID: rp.ID, Kind: memory.KindIssue, Number: 24, Title: "Later"}, To: "awaiting-approval", InputKind: "tick", Actor: "chuck"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(ctx, f.clock(),
		memory.Change{ItemID: c[0].ItemID, From: "awaiting-approval", To: "ready", Criteria: &body, InputKind: "dashboard", Actor: "cwinters8"}); err != nil {
		t.Fatal(err)
	}
	const five, more = `<a href="https://github.com/showmethebots/demos/issues/5">#5</a>`, `<a href="https://github.com/showmethebots/demos/issues/23">#23</a>`
	if home := f.get("/?tab=moving").Body.String(); !strings.Contains(home, "after "+five+", "+more+" ·") {
		t.Error("Home does not say #24 goes after #5 and #23")
	}
	page := f.get("/r/showmethebots/demos/i/24").Body.String()
	if !strings.Contains(page, "<dt>Waits for</dt><dd>"+five+", "+more+" to be closed</dd>") {
		t.Error("the issue's page does not say what it waits for")
	}
	if strings.Contains(f.get("/r/showmethebots/demos/i/8").Body.String(), "Waits for") {
		t.Error("an issue that depends on nothing says it waits")
	}
}
