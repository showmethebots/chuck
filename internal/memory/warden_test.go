package memory

import (
	"context"
	"testing"
	"time"
)

func TestWardenReports(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	item := seedIssue(t, s, repo, 1, "review")
	if _, ok, err := s.LatestWarden(ctx, item); ok || err != nil {
		t.Fatalf("empty: %v %v", ok, err)
	}
	save := func(head, verdict string, cost float64, at time.Time) {
		t.Helper()
		if err := s.SaveWarden(ctx, Warden{ItemID: item, HeadSHA: head, BaseRef: "main", CharterSHA: "c", Version: 1, Verdict: verdict,
			ModelState: "done", Calls: 1, CostUSD: cost, ReportJSON: "{}", CheckedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() string {
		t.Helper()
		m, err := s.WardenPending(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		return m[item]
	}
	save("h1", "undecided", 1, t0)
	save("h1", "pass", 1.5, t0.Add(time.Minute)) // the same head: replaced, cost and all
	save("h2", "refuse", 2, t0.Add(2*time.Minute))
	w, ok, err := s.WardenOf(ctx, item, "h1")
	if err != nil || !ok || w.Verdict != "pass" || w.CostUSD != 1.5 || !w.CheckedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("h1 = %+v %v %v", w, ok, err)
	}
	if w, _, _ = s.LatestWarden(ctx, item); w.HeadSHA != "h2" || pending() != "h2" {
		t.Errorf("latest = %+v, pending %q", w, pending())
	}
	for since, want := range map[time.Time]float64{t0: 3.5, t0.Add(2 * time.Minute): 2, t0.Add(time.Hour): 0} {
		if got, err := s.WardenSpend(ctx, since); err != nil || got != want {
			t.Errorf("spend since %v = %v %v, want %v", since, got, err, want)
		}
	}
	// Settling the newest leaves nothing pending, whatever older heads say.
	if err := s.SetWardenAfter(ctx, item, "h2", "red", "m1"); err != nil {
		t.Fatal(err)
	}
	if w, _, _ = s.LatestWarden(ctx, item); w.AfterState != "red" || w.MergeSHA != "m1" || pending() != "" {
		t.Errorf("%+v, pending %q", w, pending())
	}
	if err := s.SaveWarden(ctx, Warden{ItemID: item, BaseRef: "main", Verdict: "x", ReportJSON: "{}", CheckedAt: t0}); err == nil {
		t.Error("a report with no head was saved")
	}
}
