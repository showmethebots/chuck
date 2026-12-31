package web

import (
	"context"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/memory"
)

// #176: the dashboard says which issues an approved one waits for, and
// which of them the loop has merged: GitHub may still have those open.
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
	const merged = `<a href="https://github.com/showmethebots/demos/issues/21">#21</a> (merged)`
	const five, more = `<a href="https://github.com/showmethebots/demos/issues/5">#5</a>`, `<a href="https://github.com/showmethebots/demos/issues/23">#23</a>`
	if home := f.get("/?tab=moving").Body.String(); !strings.Contains(home, "after "+five+", "+merged+", "+more+" ·") {
		t.Error("Home does not say #24 goes after #5, #21 and #23")
	}
	page := f.get("/r/showmethebots/demos/i/24").Body.String()
	if !strings.Contains(page, "<dt>Waits for</dt><dd>"+five+", "+merged+", "+more+" to be closed on GitHub</dd>") {
		t.Error("the issue's page does not say what it waits for")
	}
	if strings.Contains(f.get("/r/showmethebots/demos/i/8").Body.String(), "Waits for") {
		t.Error("an issue that depends on nothing says it waits")
	}

	// Text chuck cannot read says so, on both pages.
	unread := "Depends on: the new table"
	for _, ch := range []memory.Change{
		{ItemID: c[0].ItemID, From: "ready", To: "awaiting-approval", InputKind: "dashboard", Actor: "cwinters8"},
		{ItemID: c[0].ItemID, From: "awaiting-approval", To: "ready", Criteria: &unread, InputKind: "dashboard", Actor: "cwinters8"},
	} {
		if _, err := f.store.Commit(ctx, f.clock(), ch); err != nil {
			t.Fatal(err)
		}
	}
	if home := f.get("/?tab=moving").Body.String(); !strings.Contains(home, "held: fix its Depends on</a> ·") {
		t.Error("Home does not say #24 is held for its text")
	}
	if page := f.get("/r/showmethebots/demos/i/24").Body.String(); !strings.Contains(page, "<dt>Waits for</dt><dd>a person: its &#34;Depends on&#34; names no issue") {
		t.Error("the issue's page does not say why it is held")
	}
}

// A plan never holds a part of it, so the part does not say it waits for it.
func TestAPartDoesNotSayItWaitsForItsPlan(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	f.approach(false) // #30, split into #33, #31 and #32
	ctx := context.Background()
	it, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, 32)
	if err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]string{
		"Depends on: the first part of #30 (#31)": `<dt>Waits for</dt><dd><a href="https://github.com/showmethebots/demos/issues/31">#31</a> to be closed on GitHub`,
		"Depends on: #30":                         "<dt>Waits for</dt><dd>a person: its &#34;Depends on&#34; names only the plan it is part of",
	} {
		for _, ch := range []memory.Change{
			{ItemID: it.ID, From: "ready", To: "awaiting-approval", InputKind: "dashboard", Actor: "cwinters8"},
			{ItemID: it.ID, From: "awaiting-approval", To: "ready", Criteria: &body, InputKind: "dashboard", Actor: "cwinters8"},
		} {
			if _, err := f.store.Commit(ctx, f.clock(), ch); err != nil {
				t.Fatal(err)
			}
		}
		if page := f.get("/r/showmethebots/demos/i/32").Body.String(); !strings.Contains(page, want) {
			t.Errorf("%q: the page lacks %s", body, want)
		}
	}
}
