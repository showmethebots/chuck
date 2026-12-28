package memory

import (
	"context"
	"testing"
	"time"
)

func TestPowersReportPerHead(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	item := seedIssue(t, s, repo, 1, "review")
	if _, ok, err := s.LatestPowers(ctx, item); ok || err != nil {
		t.Fatalf("empty: %v %v", ok, err)
	}
	save := func(head, charter, verdict string, at time.Time) {
		t.Helper()
		if err := s.SavePowers(ctx, Powers{ItemID: item, HeadSHA: head, CharterSHA: charter, Scanner: 1, Verdict: verdict, ReportJSON: "{}", CheckedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	save("h1", "", "no-charter", t0)
	save("h1", "c1", "outside", t0.Add(time.Minute)) // the same head against a charter replaces it
	save("h2", "c1", "inside", t0.Add(2*time.Minute))
	p, ok, err := s.PowersOf(ctx, item, "h1")
	if err != nil || !ok || p.CharterSHA != "c1" || p.Verdict != "outside" || !p.CheckedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("h1 = %+v %v %v", p, ok, err)
	}
	p, ok, err = s.LatestPowers(ctx, item)
	if err != nil || !ok || p.HeadSHA != "h2" {
		t.Errorf("latest = %+v %v %v", p, ok, err)
	}
	if err := s.SavePowers(ctx, Powers{ItemID: item, HeadSHA: "", Verdict: "x", ReportJSON: "{}", CheckedAt: t0}); err == nil {
		t.Error("a report with no head was saved")
	}
}
