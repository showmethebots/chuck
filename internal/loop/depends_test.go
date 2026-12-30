package loop

import (
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

// An issue that depends on another waits for it (#176).

func TestDependsOn(t *testing.T) {
	for body, want := range map[string][]int{
		"":                                    nil,
		"Depends on: #12":                     {12},
		"x\r\nDepends on: #12, #14\r\ny":      {12, 14},
		"- **Depends on:** #12 and #14.":      {12, 14},
		"  depends on #140 (presets), #115.":  {140, 115},
		"Depends on: #12\nDepends on: #12 #9": {12, 9},
		"This depends on #12":                 nil,
		"Depends one #12":                     nil,
		"Depends on: acme/other#12, a#13":     nil,
		"Depends on: https://x.test/i#12":     nil,
		"Depends on: #0, #12x, #9999999999":   nil,
	} {
		if got := DependsOn(body); !slices.Equal(got, want) {
			t.Errorf("DependsOn(%q) = %v; want %v", body, got, want)
		}
	}
}

func TestAnIssueWaitsForWhatItDependsOn(t *testing.T) {
	one := loopCfg(func(c *config.Loop) { c.WIPLimit = 1 })
	tick := func(it *Item, f Facts) Result {
		f.Doctor, f.BuilderPermissions = &DoctorResult{}, checked
		return Transition(it, repo, one, Input{Kind: InputTick, Facts: f}, now)
	}
	needs := func(n int, on ...int) *Item {
		it := issue(n, StateReady)
		it.DependsOn = on
		return it
	}
	first, next := needs(14, 12, 13), needs(15)
	for name, c := range map[string]struct {
		closed []int
		moves  []string
	}{
		"both open, or not read": {nil, []string{"issue#15:building"}},
		"one open":               {[]int{12}, []string{"issue#15:building"}},
		"both closed":            {[]int{12, 13}, []string{"issue#14:building"}},
	} {
		res := tick(first, Facts{DependsClosed: c.closed, Ready: []Item{*first, *next}})
		if got := moves(res); !slices.Equal(got, c.moves) || strings.Contains(res.Reason, "waits for") {
			t.Errorf("%s: %v, reason %q; want %v", name, got, res.Reason, c.moves)
		}
	}
	// With nothing behind it, the tick says what it waits for.
	res := tick(first, Facts{DependsClosed: []int{12}, Ready: []Item{*first}})
	if len(res.Changes) != 0 || res.Reason != "not assigned: waits for #13" {
		t.Errorf("held: %v, reason %q", moves(res), res.Reason)
	}
	// An issue that names itself does not wait for itself.
	self := needs(14, 14)
	if got := moves(tick(self, Facts{Ready: []Item{*self}})); !slices.Equal(got, []string{"issue#14:building"}) {
		t.Errorf("names itself: %v; want building", got)
	}
}

// What an approval assigns by is the body it approves, not an earlier one.
func TestApprovalReadsWhatItsOwnBodyDependsOn(t *testing.T) {
	for name, c := range map[string]struct {
		body   string
		before []int
		closed []int
		to     string
	}{
		"open":              {"Depends on: #12", nil, nil, "issue#14:ready"},
		"closed":            {"Depends on: #12", nil, []int{12}, "issue#14:building"},
		"line taken off":    {"- [ ] AC-1: x", []int{12}, nil, "issue#14:building"},
		"another one named": {"Depends on: #13", []int{12}, []int{12}, "issue#14:ready"},
	} {
		it := issue(14, StateAwaitingApproval)
		it.DependsOn = c.before
		res := Transition(it, repo, loopCfg(func(*config.Loop) {}), withFacts(dash(ActionApprove, nil), Facts{ApprovalBody: &c.body, DependsClosed: c.closed,
			Doctor: &DoctorResult{}, BuilderPermissions: checked}), now)
		if got := moves(res); !slices.Equal(got, []string{c.to}) || res.Changes[0].Criteria != &c.body {
			t.Errorf("%s: %v; want %s with the approved body kept", name, got, c.to)
		}
	}
}
