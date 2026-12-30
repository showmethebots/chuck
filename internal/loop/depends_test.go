package loop

import (
	"slices"
	"strconv"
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
		"Depends on #1, itself, and #2":       {2},

		// A heading, a list or a paragraph under it.
		"## Depends on\n\n#12": {12},
		"## Depends on\r\n\r\nPart 1 (#28), #5\r\n\r\n## Scope\r\n#7":   {28, 5},
		"### **Depends on:**\n- #12\n\nand the table\n\n- #14\n# x\n#7": {12, 14},
		"## Depends on #12\nsee #7":                                     {12},
		"## Depends on other work\n#12":                                 {12},
		"Depends on:\n- #12\n- [ ] #14\n\n- the third, #15\n\nSee #7":   {12, 14, 15},
		"Depends on:\n- #12\n  and #13\nBlocks: #15":                    {12, 13},
		"Depends on these:\n\n1. #12\n2. #14\n\n#7 is the plan":         {12, 14},
		"Depends on #12,\n#14 and\n#15\n#7":                             {12, 14, 15},
		"__Depends on__\n\n#12\n\n#7":                                   {12},
		"- [ ] Depends on #12":                                          {12},
		"1. Depends on #12":                                             {12},
		"***Depends on*** #12":                                          {12},
		"> Depends on: #12":                                             {12},

		// Each way to write an issue of this repo.
		"Depends on: https://github.com/showmethebots/demos/issues/12":                           {12},
		"Depends on: [the table](https://github.com/ShowMeTheBots/demos/pull/12#issuecomment-9)": {12},
		"Depends on: showmethebots/demos#12":                                                     {12},
		"Depends on: #12/#14":                                                                    {12, 14},

		// The first sentence, up to "blocks".
		"Depends on #12. Blocks #15.":               {12},
		"Depends on #12, blocks #15":                {12},
		"Depends on #12, and unblocks #15":          {12},
		"Depends on: #2. The rest comes from #1.":   {2},
		"Depends on #12. #14. And #16. See #7.":     {12, 14, 16},
		"## Depends on\n1. #12. See #7\n2. #14 (b)": {12, 14},

		// Nothing to wait for.
		"Depends on: none":                             nil,
		"## Depends on\n\nNothing.\n\n## Scope":        nil,
		"Depends on: N/A":                              nil,
		"Depends on: no other issue":                   nil,
		"## Depends on\n\n## Scope\n#7":                nil,
		"Depends on: -":                                nil,
		"Depends on the reader's role.":                nil,
		"## Depends on the role\n\nText.":              nil,
		"<!--\nDepends on: #N\n-->\nText":              nil,
		"Say `<!-- x` first\nDepends on: #12":          {12},
		"Depends on: #12" + strings.Repeat(" #12", 50): {12},
	} {
		if got := DependsOn(repo.FullName, 1, body); !slices.Equal(got.Issues, want) || got.Unread != "" {
			t.Errorf("DependsOn(%q) = %v; want %v", body, got, want)
		}
	}
}

// Words chuck cannot read an issue from hold the issue: they must never pass
// for "depends on nothing".
func TestDependsOnUnread(t *testing.T) {
	many := "Depends on:"
	for n := range MaxDepends + 1 {
		many += " #" + strconv.Itoa(n+2)
	}
	for body, want := range map[string]string{
		"Depends on: the new table":                   "names no issue",
		"## Depends on\n\nThe login page.":            "names no issue",
		"Depends on:\n- the new table":                "names no issue",
		"Depends on: issue 12":                        "names no issue",
		"Depends on: #12x":                            "names no issue",
		"Depends on: #12, acme/other#3":               "not an issue of this repo",
		"Depends on: https://x.test/i#12":             "not an issue of this repo",
		"Depends on: https://github.com/a/b/issues/3": "not an issue of this repo",
		"Depends on: a#13":                            "not an issue of this repo",
		"Depends on: #0":                              "not an issue of this repo",
		"Depends on: #99999999999999999999":           "not an issue of this repo",
		"Depends on: #12-#14":                         "a range",
		"Depends on #12 to #14":                       "a range",
		many:                                          "more than 20",
		"Depends on: #12\n\n## Depends on\nit":        "names no issue",
	} {
		if got := DependsOn(repo.FullName, 1, body); !strings.Contains(got.Unread, want) || got.Issues != nil {
			t.Errorf("DependsOn(%q) = %+v; want nothing read, and why: %s", body, got, want)
		}
	}
	// All of it is held, and nothing is given to a builder.
	it := issue(14, StateReady)
	it.ApprovedBody = "Depends on: the new table"
	res := Transition(it, repo, loopCfg(func(*config.Loop) {}), Input{Kind: InputTick, Facts: Facts{Ready: []Item{*it}, Doctor: &DoctorResult{}, BuilderPermissions: checked}}, now)
	if len(res.Changes) != 0 || !strings.Contains(res.Reason, "names no issue") {
		t.Errorf("held: %v, reason %q", moves(res), res.Reason)
	}
}

func TestAnIssueWaitsForWhatItDependsOn(t *testing.T) {
	one := loopCfg(func(c *config.Loop) { c.WIPLimit = 1 })
	tick := func(it *Item, f Facts) Result {
		f.Doctor, f.BuilderPermissions = &DoctorResult{}, checked
		return Transition(it, repo, one, Input{Kind: InputTick, Facts: f}, now)
	}
	needs := func(n int, body string) *Item {
		it := issue(n, StateReady)
		it.ApprovedBody = body
		return it
	}
	first, next := needs(14, "Depends on: #12, #13"), needs(15, "")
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
	self := needs(14, "Depends on: #14")
	if got := moves(tick(self, Facts{Ready: []Item{*self}})); !slices.Equal(got, []string{"issue#14:building"}) {
		t.Errorf("names itself: %v; want building", got)
	}
}

// What an approval assigns by is the body it approves, not an earlier one.
func TestApprovalReadsWhatItsOwnBodyDependsOn(t *testing.T) {
	for name, c := range map[string]struct {
		body   string
		before string
		closed []int
		to     string
	}{
		"open":              {"Depends on: #12", "", nil, "issue#14:ready"},
		"closed":            {"Depends on: #12", "", []int{12}, "issue#14:building"},
		"line taken off":    {"- [ ] AC-1: x", "Depends on: #12", nil, "issue#14:building"},
		"another one named": {"Depends on: #13", "Depends on: #12", []int{12}, "issue#14:ready"},
	} {
		it := issue(14, StateAwaitingApproval)
		it.ApprovedBody = c.before
		res := Transition(it, repo, loopCfg(func(*config.Loop) {}), withFacts(dash(ActionApprove, nil), Facts{ApprovalBody: &c.body, DependsClosed: c.closed,
			Doctor: &DoctorResult{}, BuilderPermissions: checked}), now)
		if got := moves(res); !slices.Equal(got, []string{c.to}) || res.Changes[0].Criteria != &c.body {
			t.Errorf("%s: %v; want %s with the approved body kept", name, got, c.to)
		}
	}
}
