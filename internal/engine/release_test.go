package engine

import (
	"slices"
	"testing"

	"github.com/showmethebots/chuck/internal/loop"
)

// #184: a person takes a building issue back, the next one starts at once,
// and the first goes back in the queue when they say so.
func TestTakeAnIssueBackFromItsBuilder(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.seed("issue", 15, 0, "awaiting-approval")
	fx.approve(14)
	fx.wantBuilding(14)
	fx.approve(15)
	fx.wantHeld(15) // one slot

	press := func(a loop.DashboardAction) {
		t.Helper()
		if _, err := fx.e.Act(fx.ctx, fx.repo.ID, "issue", 14, loop.DashboardInput{Action: a, Actor: "human", ActorID: human}); err != nil {
			t.Fatal(err)
		}
	}
	press(loop.ActionRelease)
	fx.wantBuilding(15)
	if it := fx.item("issue", 14); it.State != "needs-human" || it.EscalatedFrom != "ready" || !it.Approved {
		t.Fatalf("#14 is %+v; want needs-human, from ready, still approved", it)
	}
	if ls := fx.gh.issue(14).labels; slices.Contains(ls, "builder:tinker") {
		t.Errorf("#14 still has its builder's label: %v", ls)
	}

	press(loop.ActionRequeue)
	if s := fx.state("issue", 14); s != "ready" {
		t.Fatalf("#14 is %s after a re-queue with no slot free; want ready", s)
	}
	fx.tick()
	if s := fx.state("issue", 14); s != "ready" {
		t.Fatalf("#14 is %s; want ready while #15 builds", s)
	}
}
