package memory

import (
	"context"
	"testing"
	"time"
)

func TestAnswersAreAnItemsOwnInOrder(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	item := seedIssue(t, s, repo, 1, "awaiting-approval")
	other := seedIssue(t, s, repo, 2, "awaiting-approval")
	for i, a := range []Answer{{ItemID: item, UserID: 7, Login: "ana", Body: "drop Y"},
		{ItemID: other, UserID: 7, Login: "ana", Body: "elsewhere"},
		{ItemID: item, UserID: 8, Login: "bo", Body: "keep Y after all"}} {
		if err := s.InsertAnswer(ctx, a, t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Answers(ctx, item)
	if err != nil || len(got) != 2 {
		t.Fatalf("answers = %+v, %v", got, err)
	}
	if got[0].Body != "drop Y" || got[1].Login != "bo" || got[1].UserID != 8 || !got[1].CreatedAt.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("answers = %+v", got)
	}
	if err := s.InsertAnswer(ctx, Answer{ItemID: item, UserID: 7, Login: "ana"}, t0); err == nil {
		t.Error("an empty answer was recorded")
	}
}
