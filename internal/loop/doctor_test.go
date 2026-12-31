package loop

import (
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

// The doctor hold (#168): nothing ready is given out unless doctor ran on
// the repo and no check missed.

func TestDoctorHoldsReadyIssues(t *testing.T) {
	two := loopCfg(func(c *config.Loop) { c.WIPLimit = 2 })
	for name, c := range map[string]struct {
		doctor *DoctorResult
		reason string
	}{
		"not checked":  {nil, "doctor has not checked the repo"},
		"one miss":     {&DoctorResult{Misses: []string{"CODEOWNERS owner"}}, "CODEOWNERS owner"},
		"several miss": {&DoctorResult{Misses: []string{"rulesets", "secrets"}}, "rulesets, secrets"},
	} {
		facts := Facts{Doctor: c.doctor, Ready: []Item{*issue(12, StateReady), *issue(14, StateReady)}, BuilderPermissions: checked}
		res := Transition(issue(12, StateReady), repo, two, Input{Kind: InputTick, Facts: facts}, now)
		if len(res.Changes) != 0 || !strings.Contains(res.Reason, c.reason) {
			t.Errorf("%s: %v, reason %q; want no change, naming %q", name, moves(res), res.Reason, c.reason)
		}
		// An approval is taken; the issue then waits in ready.
		facts.Ready = nil
		res = Transition(issue(12, StateAwaitingApproval), repo, two, withFacts(dash(ActionApprove, nil), facts), now)
		if got := moves(res); !slices.Equal(got, []string{"issue#12:ready"}) || slices.Contains(kinds(res), string(EffectBuilderLabel)) {
			t.Errorf("%s: an approval moves %v with %v; want ready, no label", name, got, kinds(res))
		}
		// Nothing would be assigned where no builder is named.
		none := loopCfg(func(c *config.Loop) { c.Builders = nil })
		res = Transition(issue(12, StateReady), repo, none, Input{Kind: InputTick, Facts: Facts{Doctor: c.doctor, Ready: []Item{*issue(12, StateReady)}}}, now)
		if got := moves(res); !slices.Equal(got, []string{"issue#12:unstaffed"}) {
			t.Errorf("%s: no builder named: %v; want unstaffed", name, got)
		}
	}
	facts := Facts{Doctor: &DoctorResult{}, Ready: []Item{*issue(12, StateReady), *issue(14, StateReady)}, BuilderPermissions: checked}
	res := Transition(issue(12, StateReady), repo, two, Input{Kind: InputTick, Facts: facts}, now)
	if got := moves(res); !slices.Equal(got, []string{"issue#12:building", "issue#14:building"}) {
		t.Errorf("no miss: %v; want both building", got)
	}
}
