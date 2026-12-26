package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// shipped adds issue n to repo in state at time at, with an intake
// verdict whose try_it is try (nil leaves the field out, as a verdict from
// before #179 did).
func (f *pagesFixture) shipped(repo string, n int, state string, at time.Time, try *string) int64 {
	f.t.Helper()
	ctx := context.Background()
	c, err := f.store.Commit(ctx, at, memory.Change{New: &memory.Item{RepoID: f.repoID(repo), Kind: memory.KindIssue, Number: n,
		Title: fmt.Sprintf("Feature %d %s", n, hostile), CriteriaCount: 2}, To: state, InputKind: "verdict", Actor: "chuck"})
	if err != nil {
		f.t.Fatal(err)
	}
	f.intakeTry(c[0].ItemID, at, "Adds feature "+fmt.Sprint(n), nil, try)
	return c[0].ItemID
}

// intakeTry records a ready_for_approval intake run on item id and
// returns the run's id.
func (f *pagesFixture) intakeTry(id int64, at time.Time, summary string, subs []int, try *string) int64 {
	f.t.Helper()
	ctx := context.Background()
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: id, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken(fmt.Sprintf("try-%d-%s", id, summary)), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		f.t.Fatal(err)
	}
	v, err := json.Marshal(loop.IntakeVerdict{Outcome: "ready_for_approval", Summary: summary, CriteriaIDs: []string{"AC-1", "AC-2"}, SubIssues: subs, TryIt: try})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(v)}, at); err != nil {
		f.t.Fatal(err)
	}
	return run.ID
}

func ptr(s string) *string { return &s }

func TestATryItCardAsksForALookOnceAFeatureShips(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	ctx := context.Background()
	id := f.shipped("demos", 40, "done", f.clock().Add(-3*time.Hour), ptr("Open `/repos` and press Refresh: every repo shows its gate. "+hostile))
	if _, err := f.store.Commit(ctx, f.clock().Add(-3*time.Hour), memory.Change{New: &memory.Item{RepoID: f.repoID("demos"), Kind: memory.KindPR,
		Number: 41, IssueNumber: 40, Title: "PR for #40"}, To: "done", InputKind: "webhook", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	body := f.needsYou()
	if n := cards(body); n != 2 {
		t.Fatalf("%d cards; want #7's and #40's Try it:\n%s", n, body)
	}
	for _, want := range []string{`<span class="chip">Try it</span>`, "#40", "<code>/repos</code> and press Refresh: every repo shows its gate.",
		"Shipped in PR 41", "Adds feature 40", `action="/r/showmethebots/demos/i/40/tried"`, `value="checked"`, "I checked it",
		`value="skipped"`, "Skip", "Nothing changes on GitHub.",
		`href="https://github.com/showmethebots/demos/issues/new?body=Something&#43;is&#43;off&#43;after&#43;%2340&#43;shipped`} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	// It asks nothing of the loop, so it comes after every decision.
	if strings.Index(body, `<span class="chip">Try it</span>`) < strings.Index(body, `<span class="chip">Stuck</span>`) {
		t.Error("the Try it card sorts before a decision")
	}
	rec := f.postForm("/r/showmethebots/demos/i/40/tried", f.form("action", "checked", "back", "home"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("I checked it: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := act.calls(); len(got) != 0 {
		t.Errorf("I checked it reached the loop: %+v", got)
	}
	tr, err := f.store.Tryouts(ctx, f.repoID("demos"))
	if err != nil || tr[id].Outcome != memory.TryoutChecked || tr[id].Login == "" {
		t.Fatalf("tryouts = %+v, %v", tr, err)
	}
	if body := f.needsYou(); strings.Contains(body, "/i/40/tried") {
		t.Error("the card is still there after I checked it")
	}
	// The first press stands; a second one is refused.
	if rec := f.postForm("/r/showmethebots/demos/i/40/tried", f.form("action", "skipped", "back", "item")); rec.Header().Get("Location") != "/r/showmethebots/demos/i/40?refused=1" {
		t.Errorf("a second press: %q", rec.Header().Get("Location"))
	}
	if tr, _ := f.store.Tryouts(ctx, f.repoID("demos")); tr[id].Outcome != memory.TryoutChecked {
		t.Errorf("a second press changed the answer: %+v", tr[id])
	}
	if rec := f.postForm("/r/showmethebots/demos/i/40/tried", f.form("action", "close_out")); rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown press: %d", rec.Code)
	}
}

func TestOnlyRecentShippedWorkWithSomethingToTryGetsACard(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	now := f.clock()
	f.shipped("demos", 50, "done", now.Add(-time.Hour), ptr(" "))                          // intake said nothing is worth a look
	f.shipped("demos", 51, "done", now.Add(-time.Hour), nil)                               // intake from before try_it
	f.shipped("demos", 52, "done", now.Add(-15*24*time.Hour), ptr("Old news."))            // past the window
	f.shipped("demos", 53, "merging", now.Add(-time.Hour), ptr("Not live yet."))           // not shipped
	f.shipped("other", 54, "done", now.Add(-time.Hour), ptr("A repo chuck only watches.")) // read-only
	f.shipped("demos", 55, "closed", now.Add(-time.Hour), ptr("Closed without shipping."))
	body := f.needsYou()
	if strings.Contains(body, "/tried") || cards(body) != 1 {
		t.Fatalf("a Try it card for work that should have none:\n%s", body)
	}
	for _, n := range []int{50, 51, 52, 53, 54, 55} {
		repo := "demos"
		if n == 54 {
			repo = "other"
		}
		rec := f.postForm(fmt.Sprintf("/r/showmethebots/%s/i/%d/tried", repo, n), f.form("action", "checked"))
		if rec.Header().Get("Location") != "/?refused=1" {
			t.Errorf("#%d: a press with no card: %q", n, rec.Header().Get("Location"))
		}
	}
	for _, repo := range []string{"demos", "other"} {
		if tr, err := f.store.Tryouts(context.Background(), f.repoID(repo)); err != nil || len(tr) != 0 {
			t.Errorf("%s: tryouts recorded with no card: %+v, %v", repo, tr, err)
		}
	}
}

func TestAFinishedPlanGetsOneTryItCard(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.rereadPlan(ptr("Post a card with curl, then open it in the app and answer it."))
	ctx := context.Background()
	repo := f.repoID("demos")
	move := func(n int, from, to string, at time.Time) {
		t.Helper()
		it, err := f.store.ItemByNumber(ctx, repo, memory.KindIssue, n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Commit(ctx, at, memory.Change{ItemID: it.ID, From: from, To: to, InputKind: "webhook", Actor: "chuck"}); err != nil {
			t.Fatal(err)
		}
	}
	// The parts ship three weeks ago, past the window; the last one is
	// closed only now, and the plan's window runs from that.
	old := f.clock().Add(-21 * 24 * time.Hour)
	move(30, "awaiting-approval", "closed", old)
	move(31, "awaiting-approval", "done", old)
	move(32, "ready", "done", old.Add(time.Hour))
	if body := f.needsYou(); strings.Contains(body, "/tried") {
		t.Fatal("a plan with a part still open has a Try it card")
	}
	move(33, "awaiting-approval", "closed", f.clock().Add(-2*time.Hour))
	body := f.needsYou()
	for _, want := range []string{`<span class="chip">Try it</span>`, "#30, 3 parts", "Post a card with curl, then open it in the app and answer it.", "2h 0m",
		"2 of 3 shipped, 1 closed without shipping", "#31 Issue 31 (shipped)", "#33 Issue 33 (closed without shipping)",
		`action="/r/showmethebots/demos/i/30/tried"`} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	for _, n := range []int{31, 32, 33} {
		if strings.Contains(body, fmt.Sprintf("/i/%d/tried", n)) {
			t.Errorf("part #%d has a card of its own", n)
		}
	}
	if rec := f.postForm("/r/showmethebots/demos/i/31/tried", f.form("action", "checked")); rec.Header().Get("Location") != "/?refused=1" {
		t.Errorf("a press on a part: %q", rec.Header().Get("Location"))
	}
	if rec := f.postForm("/r/showmethebots/demos/i/30/tried", f.form("action", "skipped")); rec.Header().Get("Location") != "/" {
		t.Errorf("Skip on the plan: %q", rec.Header().Get("Location"))
	}
	if body := f.needsYou(); strings.Contains(body, "/tried") {
		t.Error("the plan's card is still there after Skip")
	}
}

// rereadPlan records intake reading demos' plan #30 again, keeping its
// split, with try as its try_it, and chuck taking that split.
func (f *pagesFixture) rereadPlan(try *string) {
	f.t.Helper()
	ctx := context.Background()
	parent, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, 30)
	if err != nil {
		f.t.Fatal(err)
	}
	run := f.intakeTry(parent.ID, f.clock().Add(-time.Minute), "The approach, again", []int{33, 31, 32}, try)
	if _, err := f.store.Commit(ctx, f.clock().Add(-time.Minute), memory.Change{ItemID: parent.ID, From: "awaiting-approval", To: "awaiting-approval",
		InputKind: "verdict", InputRef: fmt.Sprint(run), Actor: "chuck"}); err != nil {
		f.t.Fatal(err)
	}
}

// A card says where to go and what to do there, so a finished plan with
// nothing to try gets none: neither one whose intake said so nor one
// intaken before try_it existed (docket #4, a REST API, had a card that
// only listed its parts).
func TestAPlanWithNothingToTryGetsNoCard(t *testing.T) {
	for name, try := range map[string]*string{"intake said nothing": ptr(""), "intake from before try_it": nil} {
		t.Run(name, func(t *testing.T) {
			f, _ := newActionsFixture(t)
			f.seed()
			f.approach(false)
			if try != nil {
				f.rereadPlan(try)
			}
			ctx := context.Background()
			for _, n := range []int{30, 31, 33, 32} {
				it, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, n)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.Commit(ctx, f.clock(), memory.Change{ItemID: it.ID, From: it.State, To: "done", InputKind: "webhook", Actor: "chuck"}); err != nil {
					t.Fatal(err)
				}
			}
			if body := f.needsYou(); strings.Contains(body, "/tried") {
				t.Error("a Try it card for a plan with nothing to try")
			}
		})
	}
}

func TestTheApprovalCardSaysWhatChuckWillAskToTry(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.shipped("demos", 60, "awaiting-approval", f.clock().Add(-time.Hour), ptr("Open the inbox on a phone and press Try it."))
	body := f.needsYou()
	if !strings.Contains(body, "Once it ships, chuck will ask you to try:</p><p>Open the inbox on a phone and press Try it.") {
		t.Errorf("the criteria card does not say what chuck will ask to try:\n%s", body)
	}
	if page := f.get("/r/showmethebots/demos/i/60").Body.String(); !strings.Contains(page, "Once it ships, chuck will ask you to try:") {
		t.Error("the item page does not say what chuck will ask to try")
	}
	if strings.Contains(body, "/i/60/tried") {
		t.Error("work waiting for approval has a Try it card")
	}
}
