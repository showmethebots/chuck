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
	c, err := f.store.Commit(ctx, at,
		item(10, "Parent "+hostile, "awaiting-approval", "criteria written"),
		item(20, "First half", "awaiting-approval", "sub-issue of #10"),
		item(22, strings.Repeat("t", 200), "awaiting-approval", "sub-issue of #10"),
		item(30, "Unclear", "needs-human", "intake needs clarification"),
	)
	if err != nil {
		t.Fatal(err)
	}
	intake := func(itemID int64, token string, v loop.IntakeVerdict) {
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
	}
	intake(c[0].ItemID, "a", loop.IntakeVerdict{Outcome: "ready_for_approval", Summary: "Adds a thing " + hostile + strings.Repeat("s", 400),
		CriteriaIDs: []string{"AC-1", "AC-2"}, SubIssues: []int{20, 22},
		Supersedes: []loop.Supersedes{{Criterion: "AC-1", Test: "#3 AC-2"}}})
	intake(c[3].ItemID, "b", loop.IntakeVerdict{Outcome: "needs_clarification", Summary: "Cannot tell", Questions: []string{"Which color?"}})

	for path, wants := range map[string][]string{
		"/r/showmethebots/demos": {"Parent &lt;script&gt;", "chuck&#39;s intake summary: Adds a thing &lt;script&gt;",
			"Acceptance criteria: 2", "Split into #20, #22: approve those, not this.", "Sub-issue of #10.",
			"chuck&#39;s intake summary of #10:", "AC-1 supersedes #3 AC-2", "chuck&#39;s intake asks: Which color?",
			strings.Repeat("t", titleClip-1) + "…"},
		"/r/showmethebots/demos/i/10": {"Acceptance criteria: 2", "Split into #20, #22"},
		"/r/showmethebots/demos/i/30": {"Which color?", "Why it is here: intake needs clarification"},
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
		for _, long := range []string{strings.Repeat("t", titleClip), strings.Repeat("s", summaryClip)} {
			if strings.Contains(body, long) {
				t.Errorf("%s: text not clipped", path)
			}
		}
	}
}
