package loop

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
		"Depends on #12,\n#14 and\n#15\nSee #7":                         {12, 14, 15},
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

		"Depends on: GH-12, PR 14, issue #15": {12, 14, 15},
		"Depends on issue 12":                 {12},

		// What goes with a line that already names one.
		"Depends on: #12\n- #14\n- the third, #15\n\n- #7":                       {12, 14, 15},
		"Depends on: #12\n#14\nSee #7":                                           {12, 14},
		"- Depends on #12\n- Part of #7":                                         {12},
		"- Depends on #12\n  - and the page, #14\n- Part of #7":                  {12, 14},
		"Depends on: #12\n- [ ] AC-1: as in #7":                                  {12},
		"## Depends on #12\n\n- #14\n\nSee #7":                                   {12, 14},
		"## Depends on\n### Must land first\n- #12\n### Then\n#14\n## Scope\n#7": {12, 14},

		// A sentence wrapped on to the next line.
		"Depends on the table piece (#12) and the\nlogin page (#14).\nsee #7": {12, 14},
		"Depends on the login page and the table\npiece (#12).":               {12},
		"Depends on: #12\nPart of #7":                                         {12},
		"Depends on: none\nPart of #7":                                        nil,
		"depends on: #12\nblocks: #15":                                        {12},
		"Depends on #12, which\nblocks the page,\nand on #14":                 {12, 14},
		"Depends on: #12\nblocks: #15\n- #14":                                 {12, 14},
		"Depends on: none\nBut #7":                                            {7},
		"Depends on the table\nblocks #15":                                    nil,
		"Depends on: none\nbut #7":                                            {7},
		"Depends on: none\nrelated to #7":                                     nil,
		"Depends on the table (#12)\nand the page (#14)":                      {12, 14},
		"Depends on #12 (2 of 3)":                                             {12},

		// A comment that says nothing about it is left out.
		"Login page <!--\nmore\n-->\nDepends on: #12":       {12},
		"<!-- One line, such as\nDepends on: #N\n-->\nText": nil,
		"Text `<!--` here\nDepends on: #12\n`-->`":          {12},

		// The first sentence, up to "blocks".
		"Depends on #12. Blocks #15.":                                {12},
		"Depends on #12, blocks #15":                                 {12},
		"## Depends on\n- The blocking bug #12\n- #14\n- Blocks #15": {12, 14},
		"Depends on: #12 (blocking), #13 (blocking)":                 {12, 13},
		"Depends on: #12 and the blocking bug #13":                   {12, 13},
		"Depends on #12, and unblocks #15":                           {12},
		"Depends on: #2. The rest comes from #1.":                    {2},
		"Depends on #12. #14. And #16. See #7.":                      {12, 14, 16},
		"## Depends on\n1. #12. See #7\n2. #14 (b)":                  {12, 14},

		// Nothing to wait for.
		"Depends on: none":                             nil,
		"## Depends on\n\nNothing.\n\n## Scope":        nil,
		"Depends on: none. It can start now.":          nil,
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
		"Depends on: the new table":                                                   "names no issue",
		"## Depends on\n\nThe login page.":                                            "names no issue",
		"Depends on:\n- the new table":                                                "names no issue",
		"Depends on: #12x":                                                            "names no issue",
		"Depends on: #12, acme/other#3":                                               "not an issue of this repo",
		"Depends on: https://x.test/i#12":                                             "not an issue of this repo",
		"Depends on: https://github.com/a/b/issues/3":                                 "not an issue of this repo",
		"Depends on: a#13":                                                            "not an issue of this repo",
		"Depends on: #0":                                                              "not an issue of this repo",
		"Depends on: #99999999999999999999":                                           "not an issue of this repo",
		"Depends on: #12-#14":                                                         "a range",
		"Depends on: #12, #14 ... #16":                                                "a range",
		"Depends on: issues 12-14":                                                    "a range",
		"Depends on: PRs 12 through 14":                                               "a range",
		"Depends on: **#12** to **#14**":                                              "a range",
		"Depends on: #12 to showmethebots/demos#14":                                   "a range",
		"Depends on: issue 12 to issue 14":                                            "a range",
		"Depends on: #12 up to #14":                                                   "a range",
		"Depends on: https://github.com/showmethebots/demos/issues/12-14":             "a range",
		"Depends on: #12 (form), 14 (table)":                                          "a number",
		"Depends on: #12, 14 for the form":                                            "a number",
		"Depends on:\n- #12\n- 14 (table)":                                            "a number",
		"Depends on 12 (login)":                                                       "a number",
		"Depends on: none besides the page":                                           "names no issue",
		"Depends on: none, the page is first":                                         "names no issue",
		"Depends on the piece (#12) and the\nLogin page (#14)":                        "may run on",
		"Handle an open <!-- in it.\nDepends on: #12\n<!-- x -->":                     "inside an HTML comment",
		"Login page <!--\nDepends on: #7\n-->\nText":                                  "inside an HTML comment",
		"Depends on: #12\nrelates to #40":                                             "may run on",
		"**Depends on:** #12\n**part of:** #7":                                        "may run on",
		"Depends on: #12 14":                                                          "a number",
		"Depends on: #12, then 14":                                                    "a number",
		"Depends on: #12 plus 14":                                                     "a number",
		"A stray <!-- here.\n\n## Depends on\n\n<!-- list -->\n\n- #12":               "inside an HTML comment",
		"A stray <!-- here.\n\n## Depends on the following\n\n<!-- list -->\n\n- #12": "inside an HTML comment",
		"Depends on: #12, 14":                                                         "a number",
		"Depends on 12":                                                               "a number",
		"Depends on: #12 and 14.":                                                     "a number",
		"Depends on: none. But #12 first":                                             "names no issue",
		"Depends on: nothing except the page":                                         "names no issue",
		"Depends on: no table yet":                                                    "names no issue",
		strings.Repeat("Depends on: #12\n", MaxDepends+1):                             "more than 20 times",
		"Depends on #12 to #14":                                                       "a range",
		many:                                                                          "more than 20",
		"Depends on: #12\n\n## Depends on\nit":                                        "names no issue",
	} {
		if got := DependsOn(repo.FullName, 1, body); !strings.Contains(got.Unread, want) || got.Issues != nil {
			t.Errorf("DependsOn(%q) = %+v; want nothing read, and why: %s", body, got, want)
		}
	}
	// All of it is held, and nothing is given to a builder.
	it := issue(14, StateReady)
	it.ApprovedBody = "Depends on: the new table"
	res := Transition(it, repo, loopCfg(), Input{Kind: InputTick, Facts: Facts{Ready: []Item{*it}, Doctor: &DoctorResult{}, BuilderPermissions: checked}}, now)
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
	// Nor for a plan it is part of; naming nothing else, it is held.
	part, plan := needs(14, "Depends on: #20 (#12)"), OwnPlan{14, 20}
	if got := moves(tick(part, Facts{DependsClosed: []int{12}, OwnPlans: []OwnPlan{plan}, Ready: []Item{*part}})); !slices.Equal(got, []string{"issue#14:building"}) {
		t.Errorf("names its plan: %v; want building", got)
	}
	if res := tick(part, Facts{OwnPlans: []OwnPlan{plan}, Ready: []Item{*part}}); res.Reason != "not assigned: waits for #12" {
		t.Errorf("names its plan and an open issue: %v, reason %q", moves(res), res.Reason)
	}
	only := needs(14, "Depends on: #20")
	if res := tick(only, Facts{OwnPlans: []OwnPlan{plan}, Ready: []Item{*only}}); len(res.Changes) != 0 || !strings.Contains(res.Reason, "only the plan") {
		t.Errorf("names only its plan: %v, reason %q", moves(res), res.Reason)
	}
	if res := tick(only, Facts{OwnPlans: []OwnPlan{{15, 20}}, Ready: []Item{*only}}); res.Reason != "not assigned: waits for #20" {
		t.Errorf("another issue's plan: %v, reason %q", moves(res), res.Reason)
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
		res := Transition(it, repo, loopCfg(), withFacts(dash(ActionApprove, nil), Facts{ApprovalBody: &c.body, DependsClosed: c.closed,
			Doctor: &DoctorResult{}, BuilderPermissions: checked}), now)
		if got := moves(res); !slices.Equal(got, []string{c.to}) || res.Changes[0].Criteria != &c.body {
			t.Errorf("%s: %v; want %s with the approved body kept", name, got, c.to)
		}
	}
}

// A body as long as GitHub allows, however it is written, costs no time to
// speak of: the engine holds its lock while it reads.
func TestDependsOnIsQuick(t *testing.T) {
	for _, part := range []string{"Depends on: x,\n", "Depends on:\n", "x,\n", "- #12\n", "a/", "<!-- `a` "} {
		for _, head := range []string{"", "Depends on: #12,\n"} {
			start := time.Now()
			DependsOn(repo.FullName, 1, head+strings.Repeat(part, 65536/len(part)))
			if took := time.Since(start); took > 10*time.Second { // milliseconds, but for a slow machine
				t.Errorf("%q then many %q took %s", head, part, took)
			}
		}
	}
}
