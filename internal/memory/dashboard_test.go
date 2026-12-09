package memory

import (
	"context"
	"fmt"
	"testing"
)

func TestRecentWebhooksNewestFirstWithoutPayload(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if got, err := s.RecentWebhooks(ctx, 200); err != nil || len(got) != 0 {
		t.Fatalf("empty store: %v, %v", got, err)
	}
	for i := range 5 {
		w := Webhook{DeliveryID: fmt.Sprintf("d-%d", i), Event: "issues", Repo: "o/r", Payload: []byte(`{"x":1}`), ReceivedAt: t0}
		if i == 1 {
			w.HandledAt, w.Result = t0, "no transition"
		}
		if _, _, err := s.InsertWebhook(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.RecentWebhooks(ctx, 3)
	if err != nil || len(got) != 3 {
		t.Fatalf("recent = %d, %v", len(got), err)
	}
	if got[0].DeliveryID != "d-4" || got[2].DeliveryID != "d-2" {
		t.Errorf("order = %s..%s, want d-4..d-2", got[0].DeliveryID, got[2].DeliveryID)
	}
	if got[0].Payload != nil {
		t.Error("payload was read")
	}
	all, _ := s.RecentWebhooks(ctx, 200)
	if h := all[3]; h.DeliveryID != "d-1" || !h.HandledAt.Equal(t0) || h.Result != "no transition" {
		t.Errorf("handled row = %+v", h)
	}
}

func TestAllRunsForItemSpansStages(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	item := seedIssue(t, s, repo, 1, "building")
	other := seedIssue(t, s, repo, 2, "building")
	for i, stage := range []string{"build", "review"} {
		r, err := s.InsertRun(ctx, newRun(item, stage, fmt.Sprint("t", i)), t0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.EndRun(ctx, r.ID, RunEnd{Status: RunFinished}, t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.InsertRun(ctx, newRun(other, "build", "o"), t0); err != nil {
		t.Fatal(err)
	}
	got, err := s.AllRunsForItem(ctx, item)
	if err != nil || len(got) != 2 || got[0].Stage != "build" || got[1].Stage != "review" {
		t.Fatalf("runs = %+v, %v", got, err)
	}
}
