package loop

import (
	"slices"
	"testing"
)

// Take it back (#184): an issue leaves its builder before the handoff, frees
// its slot at once and keeps its approval.
func TestReleaseFreesTheSlot(t *testing.T) {
	stuck, next := issue(12, StateBuilding), issue(14, StateReady)
	stuck.Builder = "tinker"
	res := Transition(stuck, repo, loopCfg(), withFacts(dash(ActionRelease, nil), Facts{ActiveCount: 1,
		Ready: []Item{*next}, Doctor: &DoctorResult{}, BuilderPermissions: checked}), now)
	if got := moves(res); !slices.Equal(got, []string{"issue#12:needs-human", "issue#14:building"}) {
		t.Fatalf("moves %v", got)
	}
	c := res.Changes[0]
	if c.EscalatedFrom != StateReady || c.Reason != "taken back from tinker by cwinters8" {
		t.Errorf("change %+v; want one re-queue sends to ready, naming who took it back", c)
	}
	if !slices.ContainsFunc(res.Effects, func(e Effect) bool {
		return e.Kind == EffectBuilderUnlabel && e.Item == stuck.Key() && e.Text == "tinker"
	}) {
		t.Errorf("effects %+v; want builder:tinker taken off #12", res.Effects)
	}

	// Re-queued with the slot taken, it waits in ready, not refused.
	held := issue(12, StateNeedsHuman)
	held.Builder, held.EscalatedFrom = "tinker", StateReady
	res = Transition(held, repo, loopCfg(), withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1,
		Doctor: &DoctorResult{}, BuilderPermissions: checked}), now)
	if got := moves(res); !slices.Equal(got, []string{"issue#12:ready"}) {
		t.Errorf("re-queue: %v (%s); want ready", got, res.Reason)
	}
	// The label goes again, in case taking it back could not; an assignment
	// in the same press puts it on after that.
	labels := func(res Result) (ks []EffectKind) {
		for _, e := range res.Effects {
			if e.Kind == EffectBuilderLabel || e.Kind == EffectBuilderUnlabel {
				ks = append(ks, e.Kind)
			}
		}
		return ks
	}
	if got := labels(res); !slices.Equal(got, []EffectKind{EffectBuilderUnlabel}) {
		t.Errorf("re-queue: label effects %v", got)
	}
	res = Transition(held, repo, loopCfg(), withFacts(dash(ActionRequeue, nil), Facts{Doctor: &DoctorResult{}, BuilderPermissions: checked}), now)
	if got := labels(res); !slices.Equal(got, []EffectKind{EffectBuilderUnlabel, EffectBuilderLabel}) {
		t.Errorf("re-queue with a free slot: %v, label effects %v", moves(res), got)
	}
}

func TestReleaseOnlyWhileBuilding(t *testing.T) {
	for _, it := range []*Item{issue(12, StateReady), issue(12, StateInPR), issue(12, StateNeedsHuman), pr(13, 12, StateChangesRequested)} {
		if res := Transition(it, repo, loopCfg(), dash(ActionRelease, nil), now); len(res.Changes) != 0 || len(res.Effects) != 0 {
			t.Errorf("%s in %s: %v, %v; want nothing", it.Kind, it.State, moves(res), res.Effects)
		}
	}
}
