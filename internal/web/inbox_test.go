package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// needsYou is the inbox's Needs you tab, checked for the page headers.
func (f *pagesFixture) needsYou() string {
	f.t.Helper()
	rec := f.get("/")
	if rec.Code != http.StatusOK {
		f.t.Fatalf("/: status %d", rec.Code)
	}
	checkPageHeaders(f.t, "/", rec)
	return rec.Body.String()
}

// cards is how many decision cards the inbox shows.
func cards(body string) int { return strings.Count(body, `<article class="ask">`) }

func TestInboxShowsOnlyWhatWaitsOnAPerson(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	body := f.needsYou()
	// #7 is stuck; #5 and #6 are moving and #8 is queued, so they are not asks.
	if n := cards(body); n != 1 {
		t.Fatalf("%d cards; want only #7's:\n%s", n, body)
	}
	for _, want := range []string{"Stuck", "chuck stopped: review rounds used up", `action="/r/showmethebots/demos/i/7/act"`,
		`name="back" value="home"`, "Close out", "Takes it out of the loop.", "1 thing needs you"} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	// Queued work is never an ask: no Withdraw approval anywhere on the inbox.
	if strings.Contains(body, `value="unapprove"`) || strings.Contains(body, "/i/8/act") {
		t.Error("inbox offers Withdraw approval on queued work")
	}
	moving := f.get("/?tab=moving").Body.String()
	for _, want := range []string{"Queued", "Next", "In review", "Building", "Elsewhere", `aria-current="page">Moving`} {
		if !strings.Contains(moving, want) {
			t.Errorf("moving tab: missing %q", want)
		}
	}
	if strings.Contains(moving, `<form`) && strings.Contains(moving, "/act") {
		t.Error("moving tab draws an action")
	}
	// A press from a card comes back to the inbox.
	if rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out", "back", "home")); rec.Header().Get("Location") != "/" {
		t.Fatalf("press from the inbox: %q", rec.Header().Get("Location"))
	}
}

func TestInboxLeavesOutReadOnlyRepos(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	ctx := context.Background()
	if _, err := f.store.Commit(ctx, f.clock(), memory.Change{New: &memory.Item{RepoID: f.repoID("other"), Kind: memory.KindIssue,
		Number: 9, Title: "Watched only"}, To: "needs-human", InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	body := f.needsYou()
	if strings.Contains(body, "Watched only") || cards(body) != 1 {
		t.Errorf("inbox shows a read-only repo's item as an ask:\n%s", body)
	}
}

func TestInboxShowsAPlanOnceWithItsParts(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.live(nil)
	body := f.needsYou()
	for _, want := range []string{"Plan", "#30, 3 parts", "Approve all 2", `name="numbers" value="33,31"`,
		"One yes approves #33 and #31, in this order.", "#33: 2 criteria", "#31: 3 criteria", "summary:</p><p>The approach",
		"One GitHub sign-in, then loop:ready goes on #33 and #31 as you, in this order."} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	// The parts are inside the plan, not cards of their own.
	if strings.Contains(body, "/i/31/act") || strings.Contains(body, "/i/33/act") {
		t.Error("a part of the plan is also a card")
	}
}

func TestAFinishedPlanIsNotAnAsk(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.live(nil)
	ctx := context.Background()
	repo := f.repoID("demos")
	for _, n := range []int{31, 33} {
		it, err := f.store.ItemByNumber(ctx, repo, memory.KindIssue, n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Commit(ctx, f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-approval", To: "ready",
			InputKind: "dashboard", Actor: "cwinters8"}); err != nil {
			t.Fatal(err)
		}
	}
	body := f.needsYou()
	if strings.Contains(body, "#30, 3 parts") {
		t.Error("a plan with every part approved is still a card")
	}
	if !strings.Contains(body, "plans with every part approved") || !strings.Contains(body, "Close plan") ||
		!strings.Contains(body, `action="/r/showmethebots/demos/i/30/act"`) || !strings.Contains(body, `value="close_approach"`) {
		t.Errorf("the finished plan has no Close plan row:\n%s", body)
	}
}

func TestAMergeCardCarriesItsApproval(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	ctx := context.Background()
	at := f.clock().Add(-30 * time.Minute)
	repo := f.repoID("demos")
	c, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 20, Title: "REST API " + hostile}, To: "in-pr", InputKind: "dashboard", Actor: "cwinters8"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 47, IssueNumber: 20}, To: "awaiting-merge", InputKind: "verdict",
			Reason: "risk paths changed: AGENTS.md", Actor: "chuck"},
	)
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("ab", 20)
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: c[1].ItemID, Stage: "review", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "review", Ref: sha, TokenHash: memory.HashToken("t47"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		t.Fatal(err)
	}
	verdict := `{"outcome":"posted","summary":"s","reviewed_sha":"` + sha + `","comment_url":"https://github.com/o/r/pull/47#issuecomment-1","comment_sha256":"` +
		strings.Repeat("a", 64) + `","findings_count":0,"skills_not_run":[]}`
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: verdict}, at); err != nil {
		t.Fatal(err)
	}
	body := f.needsYou()
	for _, want := range []string{"Merge", "PR 47 for #20", "REST API &lt;script&gt;", "Reviewed clean, but chuck will not merge it on its own: risk paths changed: AGENTS.md",
		"chuck&#39;s review: clean at abababa", "Approve merge of abababa", `name="sha" value="` + sha + `"`,
		"your approval of exactly abababa goes on the PR as you, chuck/loop turns success and it merges.", "https://github.com/showmethebots/demos/pull/47"} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	// Closest to shipping comes first.
	if strings.Index(body, "PR 47 for #20") > strings.Index(body, "review rounds used up") {
		t.Error("the merge card is not first")
	}
}

func TestEveryPageCarriesTheThemeSwitch(t *testing.T) {
	f := newPagesFixture(t)
	if b := f.get("/").Body.String(); !strings.Contains(b, `data-theme-toggle hidden`) {
		t.Error("the layout has no theme switch, hidden until the script shows it")
	}
	css := f.get("/static/chuck.css").Body.String()
	for _, want := range []string{`:root[data-theme="dark"]`, `:root:not([data-theme="light"])`} {
		if !strings.Contains(css, want) {
			t.Errorf("chuck.css: missing %s", want)
		}
	}
}

func TestAHeldPartOfAPlanGetsACardOfItsOwn(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	// #31 was opened by someone outside humans and issue_authors.
	f.live(func(m map[int]*github.Issue) { m[31].User = github.User{ID: 999, Type: "User"} })
	body := f.needsYou()
	for _, want := range []string{"Approve all 1", `name="numbers" value="33"`, "#31 left out, on cards of their own",
		"Left out of #30&#39;s one yes: opened by someone outside humans and issue_authors", `action="/r/showmethebots/demos/i/31/act"`} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	if n := cards(body); n != 3 {
		t.Errorf("%d cards; want #7, the plan and #31", n)
	}
}

func TestAHeldParentGetsACardOfItsOwn(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(true)
	// #30 has criteria but was opened by someone outside humans and
	// issue_authors, so Approve all takes only its parts.
	f.live(func(m map[int]*github.Issue) { m[30].User = github.User{ID: 999, Type: "User"} })
	body := f.needsYou()
	for _, want := range []string{"Approve all 2", "#30 left out, on cards of their own",
		"Left out of #30&#39;s one yes: opened by someone outside humans and issue_authors", `action="/r/showmethebots/demos/i/30/act"`} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	if n := cards(body); n != 3 {
		t.Errorf("%d cards; want #7, the plan and #30", n)
	}
	if strings.Contains(body, "Its parts are past approval") || !strings.Contains(body, "Parts still waiting: #33 and #31") {
		t.Error("the held parent's card misstates where its parts are")
	}
}

func TestAParentLeftWithOnlyHeldPartsSaysTheyWait(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(true)
	// Both waiting parts are held, so the one yes would take only #30.
	f.live(func(m map[int]*github.Issue) {
		m[31].User = github.User{ID: 999, Type: "User"}
		m[33].User = github.User{ID: 999, Type: "User"}
	})
	body := f.needsYou()
	if strings.Contains(body, "Approve all") || strings.Contains(body, "Its parts are past approval") {
		t.Error("a plan card, or a parent that says its parts are done, while #31 and #33 wait")
	}
	for _, want := range []string{"Parts still waiting: #33 and #31", `action="/r/showmethebots/demos/i/30/act"`,
		`action="/r/showmethebots/demos/i/31/act"`, `action="/r/showmethebots/demos/i/33/act"`} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	if n := cards(body); n != 4 {
		t.Errorf("%d cards; want #7, #30, #31 and #33", n)
	}
}

func TestTheInboxUsesAWideWindow(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	body := f.needsYou()
	// The cards sit in one grid, so a wide window lays them out in columns.
	open := strings.Index(body, `<div class="cards">`)
	if open < 0 || !strings.Contains(body, `<main class="wide">`) {
		t.Fatalf("inbox: no wide main or card grid:\n%s", body)
	}
	// The first card opens inside the grid, and the grid closes right after the last.
	first, last := strings.Index(body, `<article class="ask">`), strings.LastIndex(body, "</article>")
	if first < open || last < 0 || !strings.HasPrefix(strings.TrimSpace(body[last+len("</article>"):]), "</div>") {
		t.Error("inbox: a card sits outside the grid")
	}
	if b := f.get("/?tab=moving").Body.String(); !strings.Contains(b, `<div class="flows">`) {
		t.Error("moving tab: the stage groups are not in a grid")
	}
	// Other pages keep the reading width.
	if b := f.get("/repos").Body.String(); strings.Contains(b, `class="wide"`) {
		t.Error("/repos is laid out as the inbox")
	}
	css := f.get("/static/chuck.css").Body.String()
	at := strings.Index(css, "@media (min-width: 64rem)")
	if at < 0 {
		t.Fatal("chuck.css: no wide-window block")
	}
	wide := css[at:]
	for _, want := range []string{"main.wide", ".cards, .flows { display: grid;", ".done { max-width: none; display: grid;"} {
		if !strings.Contains(wide, want) {
			t.Errorf("chuck.css wide layout: missing %s", want)
		}
	}
}

func TestChucksQuestionsAreLaidOutToRead(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	ctx := context.Background()
	at := f.clock().Add(-time.Hour)
	repo := f.repoID("demos")
	qs := []string{
		"How should it handle " + hostile + "? It cannot read secrets. Options: (a) block only on `checks` it reads; (b) ask a person; (c) widen the App. Recommended: (a).",
		"Should a review row block? Recommended: only a miss blocks.",
	}
	reason := clarifyPrefix + strings.Join(qs, "; ")
	c, err := f.store.Commit(ctx, at, memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 96, Title: "Doctor"},
		To: "needs-human", Reason: reason, InputKind: "verdict", Actor: "chuck"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: c[0].ItemID, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken("t96"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		t.Fatal(err)
	}
	v, err := json.Marshal(loop.IntakeVerdict{Outcome: "needs_clarification", Summary: "s", Questions: qs})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(v)}, at); err != nil {
		t.Fatal(err)
	}
	// A merge held for two reasons lists them one per line.
	if _, err := f.store.Commit(ctx, at, memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 47}, To: "awaiting-merge",
		Reason: holdPrefix + "risk paths `AGENTS.md`; checks failed", InputKind: "verdict", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	body := f.needsYou()
	for _, want := range []string{
		`<p class="q-text">How should it handle &lt;script&gt;alert(1)&lt;/script&gt;?</p>`,
		`<p class="q-ctx">It cannot read secrets.</p>`,
		`<li class="picked"><span class="opt-key">a</span> <span>block only on <code>checks</code> it reads <span class="rec-label">Recommended</span></span></li>`,
		`<span class="opt-key">c</span> <span>widen the App.</span>`,
		`<span class="rec-label">Recommended</span> only a miss blocks.`,
		"chuck stopped: intake needs your answers before it can write the criteria.",
		`chuck will not merge it on its own. It needs you because:</p>`, `<li>risk paths <code>AGENTS.md</code></li><li>checks failed</li>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %s", want)
		}
	}
	// The questions are laid out once, not repeated in the reason.
	if strings.Count(body, "Should a review row block?") != 1 {
		t.Error("inbox repeats a question")
	}
}
