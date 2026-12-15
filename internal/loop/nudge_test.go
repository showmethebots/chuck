package loop

import (
	"testing"
	"time"
)

// waiting is an item waiting on its builder: in state s for age, nudged
// nudgedAgo ago (zero: never).
func waiting(it *Item, age, nudgedAgo time.Duration) *Item {
	it.Builder = "tinker"
	it.StateSince = now.Add(-age)
	if nudgedAgo > 0 {
		it.NudgedAt = now.Add(-nudgedAgo)
	}
	return it
}

// The spec's tick rows for a quiet builder: one nudge past stale_hours
// (state kept, nudged_at set), then needs-human stale_hours after it.
func TestBuilderNudge(t *testing.T) {
	tick := withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1})
	runRows(t, []row{
		{name: "building, fresh", item: waiting(issue(12, StateBuilding), time.Hour, 0), in: tick,
			reason: "waiting for tinker"},
		{name: "building, stale: nudge on the issue", item: waiting(issue(12, StateBuilding), 7*time.Hour, 0), in: tick,
			moves: []string{"issue#12:building"}, effects: []string{"nudge"}, reason: "nudge: building for more than 6h"},
		{name: "changes-requested, stale: nudge on the PR", item: waiting(pr(13, 12, StateChangesRequested), 7*time.Hour, 0), in: tick,
			moves: []string{"pr#13:changes-requested"}, effects: []string{"nudge"}, reason: "waiting for tinker"},
		{name: "nudged, not yet stale again", item: waiting(pr(13, 12, StateChangesRequested), 20*time.Hour, 5*time.Hour), in: tick,
			reason: "waiting for tinker: nudged at"},
		{name: "nudged, still quiet past stale_hours", item: waiting(pr(13, 12, StateChangesRequested), 20*time.Hour, 7*time.Hour), in: tick,
			moves: []string{"pr#13:needs-human"}, reason: "tinker nudged"},
		{name: "building with no builder escalates: chuck no longer builds", item: func() *Item {
			i := issue(12, StateBuilding)
			i.StateSince = now.Add(-7 * time.Hour)
			return i
		}(), in: tick, moves: []string{"issue#12:needs-human"}, reason: "chuck no longer builds"},
		{name: "review is not the builder's wait", item: waiting(pr(13, 12, StateReview), 7*time.Hour, 0), in: tick,
			moves: []string{"pr#13:needs-human"}, reason: "stale: review"},
	})
}

func TestNudgeChangeKeepsState(t *testing.T) {
	it := waiting(pr(13, 12, StateChangesRequested), 7*time.Hour, 0)
	it.EscalatedFrom = StateReview
	res := Transition(it, repo, loopCfg(), withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1}), now)
	if len(res.Changes) != 1 {
		t.Fatalf("changes = %+v, want one", res.Changes)
	}
	c := res.Changes[0]
	if !c.Nudge || c.To != StateChangesRequested || c.EscalatedFrom != StateReview {
		t.Errorf("change = %+v; want a nudge that keeps the state and escalated_from", c)
	}
	var nudge *Effect
	for i, e := range res.Effects {
		switch e.Kind {
		case EffectNudge:
			nudge = &res.Effects[i]
		case EffectStateLabel, EffectMention:
			t.Errorf("a nudge relabels or mentions nothing; got %+v", e)
		}
	}
	if nudge == nil || nudge.Text != "tinker" || nudge.State != StateChangesRequested || nudge.Item != it.Key() {
		t.Errorf("nudge effect = %+v", nudge)
	}
	// A nudged item is escalated stale_hours after the nudge, not after
	// it entered the state.
	it.NudgedAt = now.Add(-6*time.Hour + time.Minute)
	if res := Transition(it, repo, loopCfg(), Input{Kind: InputTick}, now); len(res.Changes) != 0 {
		t.Errorf("escalated before stale_hours after the nudge: %+v", res.Changes)
	}
}
