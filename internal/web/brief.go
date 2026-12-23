package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// The longest title and summary text a page shows. All of it comes from
// GitHub or a worker's verdict, so it is clipped and rendered as text.
const (
	titleClip   = 120
	summaryClip = 300
	// listClip bounds the questions and supersedes shown for one item.
	listClip = 5
)

// clip cuts s to at most n characters, marking the cut.
func clip(n int, s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// briefer says, from what chuck has stored, what a person needs to know to
// decide on an item. It never calls GitHub.
type briefer struct {
	p       *Pages
	intake  map[int64]loop.IntakeVerdict // by item id
	review  map[int64]loop.ReviewVerdict // by item id
	issues  map[int]memory.Item          // by issue number
	split   map[int64]bool               // item ids whose split chuck accepted
	parents map[int]int                  // sub-issue number → parent number
}

func (p *Pages) briefer(ctx context.Context, repoID int64, items []memory.Item) (*briefer, error) {
	b := &briefer{p: p, intake: map[int64]loop.IntakeVerdict{}, review: map[int64]loop.ReviewVerdict{},
		issues: map[int]memory.Item{}, parents: map[int]int{},
		split: map[int64]bool{}}
	intake, err := p.Store.LatestVerdicts(ctx, repoID, string(config.StageIntake))
	if err != nil {
		return nil, err
	}
	review, err := p.Store.LatestVerdicts(ctx, repoID, string(config.StageReview))
	if err != nil {
		return nil, err
	}
	// A stored verdict that does not decode is left out, not shown raw.
	for id, s := range intake {
		var v loop.IntakeVerdict
		if json.Unmarshal([]byte(s.JSON), &v) == nil {
			b.intake[id] = v
			b.split[id] = s.Approving
		}
	}
	for id, s := range review {
		// A failed review still carries a findings count, which says nothing.
		var v loop.ReviewVerdict
		if json.Unmarshal([]byte(s.JSON), &v) == nil && v.Outcome == "posted" {
			b.review[id] = v
		}
	}
	for _, it := range items {
		if it.Kind != memory.KindIssue {
			continue
		}
		b.issues[it.Number] = it
	}
	// A verdict is a worker's word, stored whether or not chuck took it. Only
	// one that moved its issue to awaiting-approval names real sub-issues.
	for _, it := range items {
		if it.Kind != memory.KindIssue || !b.split[it.ID] {
			continue
		}
		for _, n := range b.intake[it.ID].SubIssues {
			if _, ok := b.issues[n]; ok && n != it.Number {
				b.parents[n] = it.Number
			}
		}
	}
	return b, nil
}

// waits reports whether a person has to act on an item in this state.
func waits(state string) bool {
	switch loop.State(state) {
	case loop.StateAwaitingApproval, loop.StateNeedsHuman, loop.StateAwaitingMerge, loop.StateAwaitingProdApproval:
		return true
	}
	return false
}

// lines is the context shown under an item's title. buttons is whether
// the page offers an action on it.
func (b *briefer) lines(ctx context.Context, it memory.Item, buttons bool) ([]string, error) {
	if !buttons && !waits(it.State) {
		return nil, nil
	}
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	issue, num := it, it.Number
	if it.Kind == memory.KindPR {
		issue, num = b.issues[it.IssueNumber], it.IssueNumber
	}
	v, ok := b.intake[issue.ID]
	if it.Kind == memory.KindIssue {
		var subs []string
		for _, n := range v.SubIssues {
			if b.parents[n] == num {
				subs = append(subs, fmt.Sprintf("#%d", n))
			}
		}
		if len(subs) > 0 {
			note := ""
			if loop.State(it.State) == loop.StateAwaitingApproval {
				note = ": approve those, not this"
			}
			add("Split into %s%s.", clip(summaryClip, strings.Join(subs, ", ")), note)
		}
		if parent := b.parents[num]; parent != 0 {
			add("Sub-issue of #%d.", parent)
		}
	}
	approving := loop.State(it.State) == loop.StateAwaitingApproval
	if !approving {
		t, err := b.p.Store.LatestTransition(ctx, it.ID)
		if err != nil {
			return nil, err
		}
		if t.Reason != "" {
			add("Why it is here: %s", clip(summaryClip, t.Reason))
		}
		if r, ok := b.review[it.ID]; ok && it.Kind == memory.KindPR {
			add("Review findings: %d", r.FindingsCount)
		}
	}
	// Both come from the body as last read, which is what Approve takes, not
	// from a verdict's lists.
	fromBody := func() {
		if !approving || it.Kind != memory.KindIssue {
			return
		}
		if it.CriteriaCount > 0 {
			add("Acceptance criteria: %d", it.CriteriaCount)
		}
		var tests []string
		if it.Superseded != "" {
			tests = strings.Split(it.Superseded, "\n")
		}
		for _, t := range tests[:min(len(tests), listClip)] {
			add("Supersedes %s", clip(40, t))
		}
		if n := len(tests) - listClip; n > 0 {
			add("and %d more superseded tests", n)
		}
	}
	// A sub-issue has no intake of its own: its parent's wrote it.
	if !ok {
		v, ok = b.intake[b.issues[b.parents[num]].ID]
		if ok {
			add("chuck's intake summary of #%d: %s", b.parents[num], clip(summaryClip, v.Summary))
		}
		fromBody()
		return out, nil
	}
	if v.Summary != "" {
		add("chuck's intake summary: %s", clip(summaryClip, v.Summary))
	}
	fromBody()
	if loop.State(it.State) == loop.StateNeedsHuman && v.Outcome == "needs_clarification" {
		for _, q := range v.Questions[:min(len(v.Questions), listClip)] {
			add("chuck's intake asks: %s", clip(summaryClip, q))
		}
		if n := len(v.Questions) - listClip; n > 0 {
			add("and %d more questions on the issue", n)
		}
	}
	return out, nil
}
