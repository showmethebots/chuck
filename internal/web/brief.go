package web

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
				note = ": Approve all approves them, in this order"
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
	// Both come from the issue body as last read, not from a verdict's lists.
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

// maxApproveAll bounds the issues one Approve all labels. GitHub lists at
// most 100 sub-issues; past this the page says to approve the rest one by
// one.
const maxApproveAll = 50

// approach is a parent issue chuck's intake split into sub-issues (#113),
// and what Approve all would approve: the parent first when it has
// criteria of its own, then its sub-issues in the order intake listed
// them, each only while it waits for approval.
type approach struct {
	Parent  memory.Item
	Summary string
	Waiting []memory.Item
	More    int // waiting past maxApproveAll, left for another press
}

// children are the sub-issues of a split chuck accepted, as items, in the
// order intake listed them.
func (b *briefer) children(parent memory.Item) []memory.Item {
	if parent.Kind != memory.KindIssue || !b.split[parent.ID] {
		return nil
	}
	var out []memory.Item
	for _, n := range b.intake[parent.ID].SubIssues {
		if c, ok := b.issues[n]; ok && b.parents[n] == parent.Number {
			out = append(out, c)
		}
	}
	return out
}

// parentOnly is an issue that is only an approach: split into sub-issues,
// with no criteria of its own, so there is nothing in it to build.
func (b *briefer) parentOnly(it memory.Item) bool {
	return it.CriteriaCount == 0 && len(b.children(it)) > 0
}

// approachOf is the approach a parent issue stands for, or false if it is
// not one.
func (b *briefer) approachOf(parent memory.Item) (approach, bool) {
	kids := b.children(parent)
	if len(kids) == 0 {
		return approach{}, false
	}
	a := approach{Parent: parent, Summary: clip(summaryClip, b.intake[parent.ID].Summary)}
	if parent.CriteriaCount > 0 {
		kids = append([]memory.Item{parent}, kids...)
	}
	for _, it := range kids {
		if loop.State(it.State) != loop.StateAwaitingApproval {
			continue
		}
		if len(a.Waiting) == maxApproveAll {
			a.More++
			continue
		}
		a.Waiting = append(a.Waiting, it)
	}
	return a, true
}

// Numbers are the issues Approve all labels, in order.
func (a approach) Numbers() []int {
	out := make([]int, len(a.Waiting))
	for i, it := range a.Waiting {
		out[i] = it.Number
	}
	return out
}

// Button is Approve all, or nothing when no issue waits.
func (a approach) Button() (button, bool) {
	if len(a.Waiting) == 0 {
		return button{}, false
	}
	var ns []string
	for _, n := range a.Numbers()[:min(len(a.Waiting), 2*listClip)] {
		ns = append(ns, fmt.Sprintf("#%d", n))
	}
	list := strings.Join(ns, ", ")
	if n := len(a.Waiting) - 2*listClip; n > 0 {
		list += fmt.Sprintf(" and %d more", n)
	}
	return button{Action: actionApproveAll, Label: fmt.Sprintf("Approve all %d", len(a.Waiting)),
		Confirm: "Approve " + list + " as you? Each gets loop:ready and goes to the builder in this order."}, true
}

// approachButtons swaps Approve criteria for Approve all on a parent: an
// issue that is only an approach is never approved itself, and one with
// criteria of its own is approved with its sub-issues.
func (b *briefer) approachButtons(it memory.Item, bs []button) []button {
	a, ok := b.approachOf(it)
	if !ok {
		return bs
	}
	out := slices.DeleteFunc(slices.Clone(bs), func(x button) bool { return x.Action == loop.ActionApprove })
	if all, ok := a.Button(); ok {
		out = append([]button{all}, out...)
	}
	return out
}
