package memory

import (
	"context"
	"testing"
	"time"
)

func TestTheFirstTryoutStands(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	item := seedIssue(t, s, repo, 1, "done")
	other := seedIssue(t, s, repo, 2, "done")
	ok, err := s.RecordTryout(ctx, Tryout{ItemID: item, Outcome: TryoutChecked, UserID: 7, Login: "ana"}, t0)
	if err != nil || !ok {
		t.Fatalf("first tryout: %v, %v", ok, err)
	}
	ok, err = s.RecordTryout(ctx, Tryout{ItemID: item, Outcome: TryoutSkipped, UserID: 8, Login: "bo"}, t0.Add(time.Minute))
	if err != nil || ok {
		t.Fatalf("second tryout on the same item: %v, %v; want not recorded", ok, err)
	}
	got, err := s.Tryouts(ctx, repo)
	if err != nil || len(got) != 1 {
		t.Fatalf("tryouts = %+v, %v", got, err)
	}
	if g := got[item]; g.Outcome != TryoutChecked || g.Login != "ana" || g.UserID != 7 || !g.DecidedAt.Equal(t0) {
		t.Errorf("tryout = %+v", g)
	}
	if _, err := s.RecordTryout(ctx, Tryout{ItemID: other, Outcome: "maybe", UserID: 7, Login: "ana"}, t0); err == nil {
		t.Error("an unknown outcome was recorded")
	}
	if _, err := s.RecordTryout(ctx, Tryout{ItemID: other, Outcome: TryoutSkipped, UserID: 7}, t0); err == nil {
		t.Error("a tryout with no login was recorded")
	}
}
