package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/memory"
)

// A builder that stays quiet in changes-requested gets one nudge comment
// on its PR, past stale_hours, and the item keeps its state; still quiet
// another stale_hours later, the tick hands it to a human.
func TestQuietBuilderIsNudgedThenEscalated(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write", "pull_requests": "write"})
	fx.seed("issue", 12, 0, "in-pr")
	if _, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{
		New: &memory.Item{RepoID: fx.repo.ID, Kind: "pr", Number: 13, IssueNumber: 12},
		To:  "changes-requested", Builder: "tinker", InputKind: "dashboard", Actor: "test",
	}); err != nil {
		t.Fatal(err)
	}
	fx.gh.openPR(13, 12)

	nudges := func() []string {
		var out []string
		for _, c := range fx.gh.issue(13).comments {
			if strings.Contains(c.Body, "`builder:tinker`") {
				out = append(out, c.Body)
			}
		}
		return out
	}

	fx.tick()
	if n := len(nudges()); n != 0 || fx.state("pr", 13) != "changes-requested" {
		t.Fatalf("fresh item: %d nudges, state %q", n, fx.state("pr", 13))
	}

	fx.now = fx.now.Add(7 * time.Hour)
	fx.tick()
	got := nudges()
	if len(got) != 1 {
		t.Fatalf("nudges after stale_hours = %d, want 1", len(got))
	}
	if !strings.Contains(got[0], "**changes-requested** for more than 6h") || strings.Contains(got[0], "@") {
		t.Errorf("nudge body %q", got[0])
	}
	it := fx.item("pr", 13)
	if it.State != "changes-requested" || it.NudgedAt.IsZero() {
		t.Fatalf("after the nudge: %+v; want the state kept and nudged_at set", it)
	}
	_, effs := fx.latestEffects("pr", 13)
	for _, e := range effs {
		if e.Result.Status != statusOK {
			t.Errorf("effect %s: %+v", e.Effect.Kind, e.Result)
		}
	}

	// More ticks inside stale_hours of the nudge post nothing more.
	for i := 0; i < 4; i++ {
		fx.tick()
	}
	if n := len(nudges()); n != 1 || fx.state("pr", 13) != "changes-requested" {
		t.Fatalf("after more ticks: %d nudges, state %q", n, fx.state("pr", 13))
	}

	fx.now = fx.now.Add(5 * time.Hour)
	fx.tick()
	if got := fx.state("pr", 13); got != "needs-human" {
		t.Errorf("state %q; want needs-human stale_hours after the nudge", got)
	}
	if it := fx.item("pr", 13); !it.NudgedAt.IsZero() || it.EscalatedFrom != "changes-requested" {
		t.Errorf("after escalation: %+v; want nudged_at cleared, escalated from changes-requested", it)
	}
}
