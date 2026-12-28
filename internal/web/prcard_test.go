package web

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// webhookUndo seeds a PR like docket PR 76 (#185): merged, then held for
// a person because chuck's after-merge checks could not decide two
// criteria and two regressions. Its issue is a part of a plan whose
// intake summary is about the plan, not the PR.
func webhookUndo(t *testing.T, f *pagesFixture) {
	t.Helper()
	ctx := context.Background()
	at := f.clock().Add(-5 * time.Hour)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo, err := f.store.UpsertRepo(ctx, memory.Repo{Owner: "showmethebots", Name: "docket", InstallationID: 7, AppOwner: "showmethebots", DefaultBranch: "main", Enabled: true})
	must(err)
	criteria := "Some words.\n\n" +
		"- [ ] AC-1: On local, answering a card and then calling `POST /api/cards/{id}/undo` makes the sample receiver print a second verified call.\n" +
		"- [ ] AC-2: On local, answering `yes`, undoing, and answering `no` sends three calls.\n" +
		"- [ ] AC-3: On local, undoing while the `answered` call is still being retried sends the `undone` call.\n" +
		"- [ ] AC-4: On local, undoing an answer on a card with no `webhook_url` sends no call.\n" +
		"- [ ] AC-5: On dev, undoing the answer on a card whose `webhook_url` is on `docket-webhook-test.invalid` returns 200 within 2 seconds " + hostile + "\n" +
		"- [ ] AC-6: In the swipe app on dev, the card from AC-5 is back in the deck after the undo.\n" +
		"- [ ] AC-7: The README describes the `undone` event with an example body.\n"
	c, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 11, Title: "Webhooks"}, To: "awaiting-approval", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 37, Title: "Tell a receiver when an answer is undone"}, To: "ready",
			InputKind: "dashboard", Actor: "cwinters8"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 76, IssueNumber: 37, Title: "Tell a webhook receiver when an answer is undone (#37)"},
			To: "needs-human", EscalatedFrom: "validating", InputKind: "verdict", Actor: "chuck",
			Reason: "validation: AC-5 undetermined; AC-6 undetermined; regression GET /healthz on dev undetermined; regression npx playwright test undetermined; outcome undetermined"},
	)
	must(err)
	// Approval records the issue as approved.
	_, err = f.store.Commit(ctx, at, memory.Change{ItemID: c[1].ItemID, From: "ready", To: "in-pr", InputKind: "dashboard", Actor: "cwinters8", Criteria: &criteria})
	must(err)
	run := func(itemID int64, stage, token string, v any) {
		t.Helper()
		r, err := f.store.InsertRun(ctx, memory.Run{ItemID: itemID, Stage: stage, Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
			Prompt: "p", SchemaName: stage, Ref: "main", TokenHash: memory.HashToken(token), DeadlineAt: at.Add(time.Hour)}, at)
		must(err)
		b, err := json.Marshal(v)
		must(err)
		must(f.store.EndRun(ctx, r.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(b)}, at))
	}
	// The plan's split, so #37 is a part of #11.
	run(c[0].ItemID, "intake", "i11", loop.IntakeVerdict{Outcome: "ready_for_approval", Summary: "#11 covers three behaviors, so I split it.", SubIssues: []int{37}})
	_, err = f.store.Commit(ctx, at, memory.Change{ItemID: c[0].ItemID, From: "awaiting-approval", To: "awaiting-approval", InputKind: "verdict", InputRef: "1", Actor: "chuck"})
	must(err)
	head := "c65967287e986c5ab3e8fa74c56d168fc433c701"
	run(c[2].ItemID, "review", "r76", loop.ReviewVerdict{Outcome: "posted", ReviewedSHA: head, FindingsCount: 0,
		CommentURL: "https://github.com/showmethebots/docket/pull/76#issuecomment-99"})
	run(c[2].ItemID, "validate", "v76", loop.ValidateVerdict{Outcome: "undetermined", TestedSHA: "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432",
		Criteria: []loop.Check{
			{ID: "AC-1", Result: "pass"}, {ID: "AC-2", Result: "pass"}, {ID: "AC-3", Result: "pass"}, {ID: "AC-4", Result: "pass"},
			{ID: "AC-5", Result: "undetermined", Notes: "The dev test token was not in the run's credentials, so no card could be made on dev."},
			{ID: "AC-6", Result: "undetermined", Notes: "Needs the card from AC-5."},
			{ID: "AC-7", Result: "pass"},
		},
		Regressions: []loop.Check{
			{Name: "GET /healthz on dev answers 200 with the deployed commit", Result: "undetermined", Notes: "dev answered 401 " + hostile},
			{Name: "npx playwright test (end-to-end suite against dev)", Result: "undetermined", Notes: "Not run: no dev token."},
		}})
	must(f.store.SetPRText(ctx, c[2].ItemID, memory.PRText{Body: "Built by Usher, a builder minion.\n\n## What changed\n\n" +
		"- Undoing an answer saves an `undone` event. " + hostile + "\n- **Where it goes:** to the address the answer's call went to.\n\n" +
		"Closes #37\n<!-- hidden marker -->\n\n## Evidence\n\n- `npm test`: 488 passed.\n",
		Additions: 452, Deletions: 83, Files: 13, Commits: 11}))
}

func TestAPRCardSaysWhatThePRIs(t *testing.T) {
	f, _ := newActionsFixture(t)
	webhookUndo(t, f)
	for _, path := range []string{"/", "/r/showmethebots/docket/i/76"} {
		body := f.get(path).Body.String()
		for _, want := range []string{
			"It merged. Checking it after the merge, chuck could not confirm 4 things, so it stopped for you.",
			"chuck&#39;s checks after merge (tested 9f8e7d6): 4 could not be decided, 5 passed",
			`<span class="mark">Could not tell</span> <span class="mono">AC-5</span>`,
			"On dev, undoing the answer on a card whose <code>webhook_url</code> is on",
			"The dev test token was not in the run&#39;s credentials",
			"GET /healthz on dev answers 200 with the deployed commit", "dev answered 401 &lt;script&gt;",
			"5 passed</summary>",
			`Builds <a href="/r/showmethebots/docket/i/37">#37</a> Tell a receiver when an answer is undone`,
			"chuck&#39;s review counted no findings at c659672",
			`<a href="https://github.com/showmethebots/docket/pull/76#issuecomment-99">read it</a>`,
			"&#43;452 −83 · 13 files · 11 commits",
			"What the PR says it changes", `<p class="ph">What changed</p>`, "<strong>Where it goes:</strong>",
			"Undoing an answer saves an <code>undone</code> event. &lt;script&gt;",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		for _, not := range []string{"intake summary", "covers three behaviors", "Closes #37", "hidden marker", "Why it is here"} {
			if strings.Contains(body, not) {
				t.Errorf("%s: shows %q", path, not)
			}
		}
	}
	// The card keeps what chuck recorded, folded, and says what Re-queue does.
	body := f.needsYou()
	for _, want := range []string{"What chuck recorded:</p><p>validation: AC-5 undetermined", "Runs chuck&#39;s after-merge checks again.", ">Check it again</button>"} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	// The page says the state in words.
	page := f.get("/r/showmethebots/docket/i/76").Body.String()
	for _, want := range []string{"Stuck, needs you", "being checked after merge", "5h 0m ago"} {
		if !strings.Contains(page, want) {
			t.Errorf("item page: missing %q", want)
		}
	}
}

// A review comment link is offered only when it points into the PR's own
// conversation on GitHub.
func TestPRViewLinksOnlyItsOwnReview(t *testing.T) {
	rp := memory.Repo{Owner: "o", Name: "r"}
	it := memory.Item{Kind: memory.KindPR, Number: 4}
	for url, want := range map[string]bool{
		"https://github.com/o/r/pull/4#issuecomment-1":         true,
		"https://github.com/o/r/pull/44#issuecomment-1":        false,
		"https://github.com/o/r/pull/4":                        false,
		"https://evil.example/o/r/pull/4#x":                    false,
		"https://github.com/o/r/pull/4#x\"><script>":           false,
		"javascript:alert(1)//https://github.com/o/r/pull/4#a": false,
	} {
		b, _ := json.Marshal(loop.ReviewVerdict{Outcome: "posted", CommentURL: url})
		v := prViewOf(rp, it, nil, []memory.Run{{ID: 1, Stage: "review", VerdictJSON: string(b)}})
		if (v.ReviewURL != "") != want {
			t.Errorf("%s: linked %v, want %v", url, v.ReviewURL != "", want)
		}
	}
}

func TestTidyDescAndHeadings(t *testing.T) {
	got := tidyDesc("Intro\n<!-- a\nb -->\nFixes #12\nfixes: #3.\nSee #12 for more.\n")
	if got != "Intro\n\n\n\nSee #12 for more." && strings.Contains(got, "Fixes") {
		t.Errorf("tidyDesc kept a closing line: %q", got)
	}
	if strings.Contains(got, "<!--") || !strings.Contains(got, "See #12 for more.") {
		t.Errorf("tidyDesc: %q", got)
	}
	p := proseOf("## What changed ##\n- a\n#12 is not a heading")
	if len(p.Head) != 3 || !p.Head[0].Heading || p.Head[0].Text != "What changed" || p.Head[2].Heading {
		t.Errorf("headings: %+v", p.Head)
	}
	if s := spans("a **b** `**c**` **d"); len(s) != 5 || !s[1].Bold || s[1].Text != "b" || !s[3].Code || s[4].Text != " **d" {
		t.Errorf("spans: %+v", s)
	}
}

// A PR stopped after validation with no failed row was stopped for
// something no row shows (a smoke flow or the e2e suite not reported, the
// deployed sha not the tested one), so its card never says the checks
// passed, and a zero-count review is never called clean.
func TestPRStatusNeverClaimsWhatItDidNotSee(t *testing.T) {
	it := memory.Item{State: string(loop.StateNeedsHuman), EscalatedFrom: string(loop.StateValidating)}
	v := prView{Checked: "chuck's checks after merge: 2 passed"}
	why, _ := prStatus(it, "smoke flow login not reported", v)
	if strings.Contains(why, "passed") || !strings.HasPrefix(why, "It merged, but chuck stopped after checking it: smoke flow login not reported") {
		t.Errorf("why = %q", why)
	}
	held := memory.Item{State: string(loop.StateAwaitingMerge)}
	why, _ = prStatus(held, "the review posted no comment of its own", prView{Review: "chuck's review counted no findings at abc1234"})
	if strings.Contains(strings.ToLower(why), "clean") {
		t.Errorf("held why = %q", why)
	}
}

// After Check it again, a rerun that ends with no verdict answers for the
// PR: the card says it did not finish and shows none of the older run's
// rows (round 2 of #185's review).
func TestAnUnfinishedRerunIsNotTheOldRun(t *testing.T) {
	rp := memory.Repo{Owner: "o", Name: "r"}
	it := memory.Item{Number: 76, State: string(loop.StateNeedsHuman), EscalatedFrom: string(loop.StateValidating)}
	old, _ := json.Marshal(loop.ValidateVerdict{Outcome: "undetermined", Criteria: []loop.Check{{ID: "AC-5", Result: "undetermined"}}})
	runs := []memory.Run{
		{ID: 1, Stage: "validate", Status: memory.RunFinished, VerdictJSON: string(old)},
		{ID: 2, Stage: "validate", Status: memory.RunTimedOut},
	}
	v := prViewOf(rp, it, nil, runs)
	if len(v.Checks) != 0 || !v.Unfinished || v.RunURL != "/r/o/r/runs/2" {
		t.Fatalf("view = %+v", v)
	}
	why, _ := prStatus(it, "validate failed: timed out", v)
	if why != "It merged, but chuck's check after the merge did not finish: validate failed: timed out" {
		t.Errorf("why = %q", why)
	}
	// A rerun still going shows nothing yet, never the older rows.
	runs[1].Status = memory.RunRunning
	if v := prViewOf(rp, it, nil, runs); len(v.Checks) != 0 || v.Unfinished || v.Checked != "" {
		t.Errorf("running view = %+v", v)
	}
}
