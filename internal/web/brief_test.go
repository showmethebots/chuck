package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

func TestPagesSayWhatIsWaiting(t *testing.T) {
	f := newPagesFixture(t)
	ctx := context.Background()
	at := f.clock().Add(-time.Hour)
	repo, err := f.store.UpsertRepo(ctx, memory.Repo{Owner: "showmethebots", Name: "demos", InstallationID: 7, AppOwner: "showmethebots", DefaultBranch: "main", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	item := func(n int, title, state, reason string) memory.Change {
		return memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: n, Title: title},
			To: state, Reason: reason, InputKind: "tick", Actor: "chuck"}
	}
	// The parent's body holds three criteria, one more than its verdict lists.
	parent := item(10, "Parent "+hostile, "awaiting-approval", "criteria written")
	parent.New.CriteriaCount = 3
	c, err := f.store.Commit(ctx, at,
		parent,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 20, Title: "First half", CriteriaCount: 7},
			To: "awaiting-approval", InputKind: "tick", Actor: "chuck"},
		item(22, strings.Repeat("t", 200), "awaiting-approval", "sub-issue of #10"),
		item(30, "Unclear", "needs-human", "intake needs clarification"),
	)
	if err != nil {
		t.Fatal(err)
	}
	intake := func(itemID int64, token string, v loop.IntakeVerdict) int64 {
		t.Helper()
		run, err := f.store.InsertRun(ctx, memory.Run{ItemID: itemID, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
			Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken(token), DeadlineAt: at.Add(time.Hour)}, at)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(b)}, at); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	// A sub-issue's row lists what its own body supersedes.
	if err := f.store.SetItemText(ctx, c[1].ItemID, "First half", 7, "#3 AC-2"); err != nil {
		t.Fatal(err)
	}
	parentRun := intake(c[0].ItemID, "a", loop.IntakeVerdict{Outcome: "ready_for_approval", Summary: "Adds a thing " + hostile + strings.Repeat("s", 400),
		CriteriaIDs: []string{"AC-1", "AC-2"}, SubIssues: []int{20, 22},
		Supersedes: []loop.Supersedes{{Criterion: "AC-1", Test: "#3 AC-2"}}})
	// chuck takes the parent's split, and refuses the one #30 claims.
	intake(c[3].ItemID, "b", loop.IntakeVerdict{Outcome: "needs_clarification", Summary: "Cannot tell", Questions: []string{"Which color?"},
		SubIssues: []int{40}})
	if _, err := f.store.Commit(ctx, at, memory.Change{ItemID: c[0].ItemID, From: "awaiting-approval", To: "awaiting-approval",
		InputKind: "verdict", InputRef: fmt.Sprint(parentRun), Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	// A held PR, and an item whose newer run failed.
	held, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 40, Title: "Unrelated"}, To: "awaiting-approval", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 50, IssueNumber: 20, Title: "Held"}, To: "awaiting-merge",
			Reason: "held: risk path", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 60, Title: "Retried"}, To: "needs-human", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 51, IssueNumber: 40, Title: "Unreviewed"}, To: "needs-human",
			Reason: "review failed", InputKind: "tick", Actor: "chuck"},
	)
	if err != nil {
		t.Fatal(err)
	}
	run := func(itemID int64, stage, token, status, verdict string) {
		t.Helper()
		r, err := f.store.InsertRun(ctx, memory.Run{ItemID: itemID, Stage: stage, Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
			Prompt: "p", SchemaName: stage, Ref: "main", TokenHash: memory.HashToken(token), DeadlineAt: at.Add(time.Hour)}, at)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.EndRun(ctx, r.ID, memory.RunEnd{Status: status, VerdictJSON: verdict}, at); err != nil {
			t.Fatal(err)
		}
	}
	run(held[1].ItemID, "review", "c", memory.RunFinished, `{"outcome":"posted","findings_count":3}`)
	run(held[3].ItemID, "review", "f", memory.RunFinished, `{"outcome":"failed","findings_count":0}`)
	run(held[2].ItemID, "intake", "d", memory.RunFinished, `{"outcome":"needs_clarification","questions":["Old question?"]}`)
	run(held[2].ItemID, "intake", "e", memory.RunTimedOut, "")
	for _, path := range []string{"/r/showmethebots/demos", "/r/showmethebots/demos/i/40", "/r/showmethebots/demos/i/51", "/r/showmethebots/demos/i/60"} {
		body := f.get(path).Body.String()
		for _, not := range []string{"Review findings: 0", "Old question?", "Split into #40", "Sub-issue of #30"} {
			if strings.Contains(body, not) {
				t.Errorf("%s: shows %q", path, not)
			}
		}
	}
	body := f.get("/r/showmethebots/demos/i/50").Body.String()
	// A PR's page says what the PR is (#185), not its issue's plan.
	for _, want := range []string{"chuck will not merge it on its own: held: risk path", "chuck&#39;s review counted 3 findings",
		`Builds <a href="/r/showmethebots/demos/i/20">#20</a> First half`} {
		if !strings.Contains(body, want) {
			t.Errorf("held PR: missing %q", want)
		}
	}
	if strings.Contains(body, "intake summary") {
		t.Error("held PR: shows the intake summary of its issue's plan")
	}

	for path, wants := range map[string][]string{
		"/r/showmethebots/demos": {"Parent &lt;script&gt;", "chuck&#39;s intake summary:</p><p>Adds a thing &lt;script&gt;",
			"Acceptance criteria: 3", "Acceptance criteria: 7", "Split into #20, #22: approve them with Approve all on the repo page.", "Sub-issue of #10.",
			"chuck&#39;s intake summary of #10:", "Supersedes #3 AC-2", `<p class="q-text">Which color?</p>`,
			strings.Repeat("t", titleClip-1) + "…"},
		"/r/showmethebots/demos/i/10": {"Acceptance criteria: 3", "Split into #20, #22"},
		"/r/showmethebots/demos/i/30": {"Which color?", "Why it is here:</p><p>intake needs clarification"},
	} {
		rec := f.get(path)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body)
		}
		checkPageHeaders(t, path, rec)
		body := rec.Body.String()
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Errorf("%s: missing %q", path, w)
			}
		}
		if strings.Contains(body, strings.Repeat("t", titleClip)) {
			t.Errorf("%s: title not clipped", path)
		}
	}
}

// Item and repo pages lay out long text like the inbox (#159): intake's
// questions as the inbox's list and unclipped at the brief's length, a
// clarification reason that does not repeat them, a held merge's holds
// as a list, and backticked text as code.
func TestPagesLayOutLongText(t *testing.T) {
	f := newPagesFixture(t)
	ctx := context.Background()
	at := f.clock().Add(-time.Hour)
	repo, err := f.store.UpsertRepo(ctx, memory.Repo{Owner: "showmethebots", Name: "demos", InstallationID: 7, AppOwner: "showmethebots", DefaultBranch: "main", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	long := "Should the server run `doctor` before it assigns work? " + strings.Repeat("It matters because the gate is new. ", 12) +
		"Options: (a) block only on checks the App can read; (b) block on a saved report. Recommended: (a), so fixing the repo restarts work."
	c, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 96, Title: "Doctor"}, To: "needs-human",
			Reason: clarifyPrefix + long, InputKind: "verdict", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 47, Title: "Held " + hostile}, To: "awaiting-merge",
			Reason: holdPrefix + "risk paths `AGENTS.md`; auto_merge off", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 48, Title: "Skills sync"}, To: "awaiting-merge",
			Reason: holdPrefix + "risk paths " + strings.Repeat("`.claude/skills/x/SKILL.md`, ", 400) + "`end-of-list`", InputKind: "tick", Actor: "chuck"},
	)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: c[0].ItemID, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken("q"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := json.Marshal(loop.IntakeVerdict{Outcome: "needs_clarification", Summary: "Adds `doctor` " + hostile, Questions: []string{long}})
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(v)}, at); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/r/showmethebots/demos/i/96", "/r/showmethebots/demos"} {
		body := f.get(path).Body.String()
		for _, want := range []string{
			`<p class="q-text">Should the server run <code>doctor</code> before it assigns work?</p>`,
			"It matters because the gate is new.</p>", // the context ends before the options
			`<span class="opt-key">a</span>`, `<li class="picked">`,
			`<p class="rec-why">So fixing the repo restarts work.</p>`,
			"Why it is here: intake needs your answers before it can write the criteria.",
			"chuck&#39;s intake summary:</p><p>Adds <code>doctor</code> &lt;script&gt;",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		if n := strings.Count(body, `<p class="q-text">Should the server run`); n != 1 {
			t.Errorf("%s: the question is laid out %d times, want once", path, n)
		}
	}
	body := f.get("/r/showmethebots/demos/i/47").Body.String()
	for _, want := range []string{"It needs you because:", "<li>risk paths <code>AGENTS.md</code></li>", "<li>auto_merge off</li>", "Held &lt;script&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("held PR: missing %q", want)
		}
	}
	if strings.Contains(body, "Why it is here: "+holdPrefix) {
		t.Error("held PR: holds shown as one line")
	}
	// A hold listing every risk path is clipped like the inbox's, on both
	// pages (the history below still keeps it whole, folded).
	for _, path := range []string{"/r/showmethebots/demos/i/48", "/r/showmethebots/demos"} {
		body := f.get(path).Body.String()
		if strings.Contains(body, "end-of-list</code></li>") || !strings.Contains(body, "…</li>") {
			t.Errorf("%s: a long hold is not clipped", path)
		}
	}
	// The history keeps the whole reason, folded after its start.
	body = f.get("/r/showmethebots/demos/i/96").Body.String()

	if !strings.Contains(body, `<details class="long"><summary><span class="head">`+clarifyPrefix+"Should the server run <code>doctor</code>") ||
		!strings.Contains(body, "(a), so fixing the repo restarts work.</p></div></details>") {
		t.Error("item 96: the long transition reason is not folded whole")
	}
}

func TestFoldCutsOnAWord(t *testing.T) {
	if got := fold("short"); got.Head != "" || got.Full != "short" {
		t.Errorf("fold(short) = %+v", got)
	}
	s := strings.Repeat("word ", 50)
	got := fold(s)
	if got.Full != strings.TrimSpace(s) || !strings.HasSuffix(got.Head, "word…") || len([]rune(got.Head)) > foldAt+1 {
		t.Errorf("fold(long) = %+v", got)
	}
}
