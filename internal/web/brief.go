package web

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// titleClip is the longest title a page shows and summaryClip the longest
// list of a split's sub-issues. Both come from GitHub or a worker's
// verdict, so they are clipped and rendered as text; summaries and reasons
// are laid out instead (#165, proseOf).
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

// foldAt is how much of a long reason a table row shows before the rest
// folds away (#159).
const foldAt = 160

// folded is a long text cut for a table: Head, its start ending on a word,
// and Full, all of it. Head is empty when the text fits.
type folded struct {
	Head, Full string
}

func fold(s string) folded {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= foldAt {
		return folded{Full: s}
	}
	head := string(r[:foldAt])
	if i := strings.LastIndex(head, " "); i > foldAt/2 {
		head = head[:i]
	}
	return folded{Head: strings.TrimRight(head, " ,;:") + "…", Full: s}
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
	// rereading maps a part of a plan intake is reading again (#169), or
	// asking about, to its parent: it asks nothing until a new split is
	// accepted. It is known by the split chuck last accepted.
	rereading map[int]int
}

func (p *Pages) briefer(ctx context.Context, repoID int64, items []memory.Item) (*briefer, error) {
	b := &briefer{p: p, intake: map[int64]loop.IntakeVerdict{}, review: map[int64]loop.ReviewVerdict{},
		issues: map[int]memory.Item{}, parents: map[int]int{},
		split: map[int64]bool{}, rereading: map[int]int{}}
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
		// A plan sent back to intake (#169) has no split in force, even
		// before its new run exists: its parts wait for it (rereading).
		if rereadingState(it) {
			b.split[it.ID] = false
		}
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
	// A plan sent back to intake (#169) has no split in force until intake
	// answers again: its parts are the last accepted one's.
	approved, err := p.Store.LatestApprovedVerdicts(ctx, repoID, string(config.StageIntake))
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if it.Kind != memory.KindIssue || !rereadingState(it) {
			continue
		}
		var v loop.IntakeVerdict
		if json.Unmarshal([]byte(approved[it.ID]), &v) != nil {
			continue
		}
		for _, n := range v.SubIssues {
			if _, ok := b.issues[n]; ok && n != it.Number {
				b.rereading[n] = it.Number
			}
		}
	}
	return b, nil
}

// rereadingState is an issue intake is reading, or stopped on: once it
// was a plan, its parts wait for it.
func rereadingState(it memory.Item) bool {
	st := loop.State(it.State)
	return st == loop.StateIntake || st == loop.StateNeedsHuman && it.EscalatedFrom == string(loop.StateIntake)
}

// planOpen is a plan none of whose parts is past approval, so feedback
// on it may change any of them (#169): a part already approved keeps the
// criteria it was approved with, which review and validate check against.
func (b *briefer) planOpen(parent memory.Item) bool {
	for _, it := range append([]memory.Item{parent}, b.children(parent)...) {
		switch loop.State(it.State) {
		case loop.StateAwaitingApproval, loop.StateClosed:
		default:
			return false
		}
	}
	return true
}

// rereadOf is the plan a part waits on while intake reads it again, or 0.
// A part waiting for approval asks nothing then: its plan may change.
func (b *briefer) rereadOf(it memory.Item) int {
	if it.Kind != memory.KindIssue || loop.State(it.State) != loop.StateAwaitingApproval {
		return 0
	}
	return b.rereading[it.Number]
}

// waits reports whether a person has to act on an item in this state.
func waits(state string) bool {
	switch loop.State(state) {
	case loop.StateAwaitingApproval, loop.StateNeedsHuman, loop.StateAwaitingMerge, loop.StateAwaitingProdApproval:
		return true
	}
	return false
}

// briefLine is one piece of the context under an item's title (#159): a
// line of text, or intake's questions laid out like the inbox's, or a
// held merge's holds as a list under its line.
type briefLine struct {
	Text  string
	Asks  []ask
	Holds []string
}

// lines is the context shown under an item's title. buttons is whether
// the page offers an action on it.
func (b *briefer) lines(ctx context.Context, it memory.Item, buttons bool) ([]briefLine, error) {
	if !buttons && !waits(it.State) {
		return nil, nil
	}
	var out []briefLine
	add := func(format string, a ...any) { out = append(out, briefLine{Text: fmt.Sprintf(format, a...)}) }
	reasonAt := -1 // where the reason line is, to lay it out once the questions are known
	var reason string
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
				note = ": approve them with Approve all on the repo page"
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
			reason, reasonAt = t.Reason, len(out)
			if hs := holdsOf(clip(detailClip, t.Reason)); hs != nil {
				out = append(out, briefLine{Text: "chuck held it for you:", Holds: hs})
			} else {
				add("Why it is here:\n\n%s", t.Reason)
			}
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
	// A PR's own card says what the PR is (#185); the intake of the
	// issue it builds is on that issue's page.
	if it.Kind == memory.KindPR {
		return out, nil
	}
	// A sub-issue has no intake of its own: its parent's wrote it.
	if !ok {
		v, ok = b.intake[b.issues[b.parents[num]].ID]
		if ok {
			add("chuck's intake summary of #%d:\n\n%s", b.parents[num], v.Summary)
		}
		fromBody()
		return out, nil
	}
	if v.Summary != "" {
		add("chuck's intake summary:\n\n%s", v.Summary)
	}
	if approving {
		if l := tryLater(v, len(b.children(it)) > 0); l != "" {
			add("%s", l)
		}
	}
	fromBody()
	if loop.State(it.State) == loop.StateNeedsHuman && v.Outcome == "needs_clarification" {
		asks := make([]ask, 0, listClip)
		for _, q := range v.Questions[:min(len(v.Questions), listClip)] {
			asks = append(asks, parseAsk(clip(detailClip, q)))
		}
		if len(asks) > 0 {
			out = append(out, briefLine{Text: "chuck asks", Asks: asks})
			// The reason repeats the questions; they are laid out here.
			if reasonAt >= 0 && strings.HasPrefix(reason, clarifyPrefix) {
				out[reasonAt] = briefLine{Text: "Why it is here: intake needs your answers before it can write the criteria."}
			}
		}
		if n := len(v.Questions) - listClip; n > 0 {
			add("and %d more questions on the issue", n)
		}
	}
	return out, nil
}

// maxApproveAll bounds the issues one Approve all labels. GitHub lists at
// most 100 sub-issues; past this the card says to press again.
const maxApproveAll = 50

// liveIssues is the repo's open issues as GitHub listed them just now:
// what Approve all checks each issue against, so a press approves only
// what GitHub still says (#113). ok is false when GitHub was not read.
type liveIssues struct {
	ok       bool
	byNumber map[int]github.Issue
}

func newLiveIssues(issues []github.Issue, ok bool) liveIssues {
	l := liveIssues{ok: ok, byNumber: map[int]github.Issue{}}
	for _, is := range issues {
		l.byNumber[is.Number] = is
	}
	return l
}

// heldIssue is an issue of an approach that waits for approval but that
// Approve all leaves out: it is approved on its own, after a person has
// read it.
type heldIssue struct {
	memory.Item
	Why string
}

// approach is a parent issue chuck's intake split into sub-issues (#113),
// and what Approve all would approve: the parent first when it has
// criteria of its own, then its sub-issues in the order intake listed
// them, each only while it waits for approval and nothing holds it.
type approach struct {
	Parent  memory.Item
	Summary string
	Waiting []memory.Item
	Held    []heldIssue
	More    int  // waiting past maxApproveAll, left for another press
	Unread  bool // GitHub could not be read, so nothing is offered
	// ParentOnly is a parent with no criteria of its own: it is never
	// built, and approving it closes it out of the loop.
	ParentOnly bool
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

// hold says why Approve all leaves an issue of an approach out, or "".
// Everything it reads is GitHub's word as of the live read: that the issue
// is still a sub-issue of this parent, that its body retires no test, and
// that a person in humans or a bot in issue_authors opened it, since
// on a public repo anyone can open an issue and anyone who can triage can
// attach it. #113's holds.
func (b *briefer) hold(rp memory.Repo, parent, it memory.Item, live liveIssues) string {
	is, ok := live.byNumber[it.Number]
	switch {
	case !ok:
		return "not among the open issues chuck just read from GitHub; approve it on its own"
	case it.Number != parent.Number && !strings.HasSuffix(strings.ToLower(is.ParentIssueURL),
		strings.ToLower(fmt.Sprintf("/repos/%s/%s/issues/%d", rp.Owner, rp.Name, parent.Number))):
		return fmt.Sprintf("GitHub no longer lists it under #%d; approve it on its own", parent.Number)
	case len(loop.SupersedesTargets(is.Body)) > 0:
		return "it retires tests (Supersedes); approve it on its own"
	case !slices.Contains(b.p.IssueAuthors, is.User.ID) && (b.p.auth == nil || b.p.auth.IsHuman == nil || !b.p.auth.IsHuman(is.User.ID)):
		return "opened by someone outside humans and issue_authors; approve it on its own"
	}
	return ""
}

// approachOf is the approach a parent issue stands for, checked against
// GitHub's live list, or false if it is not one.
func (b *briefer) approachOf(rp memory.Repo, parent memory.Item, live liveIssues) (approach, bool) {
	kids := b.children(parent)
	if len(kids) == 0 {
		return approach{}, false
	}
	a := approach{Parent: parent, Summary: b.intake[parent.ID].Summary,
		ParentOnly: parent.CriteriaCount == 0, Unread: !live.ok}
	if !a.ParentOnly {
		kids = append([]memory.Item{parent}, kids...)
	}
	for _, it := range kids {
		if loop.State(it.State) != loop.StateAwaitingApproval {
			continue
		}
		if !live.ok {
			a.Held = append(a.Held, heldIssue{Item: it, Why: "GitHub could not be read just now; reload to try again"})
			continue
		}
		if why := b.hold(rp, parent, it, live); why != "" {
			a.Held = append(a.Held, heldIssue{Item: it, Why: why})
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

// Shown is whether the repo page has anything to ask about it.
func (a approach) Shown() bool {
	return len(a.Waiting) > 0 || len(a.Held) > 0 || a.closable()
}

// closable is a parent that is only an approach and still waits.
func (a approach) closable() bool {
	return a.ParentOnly && loop.State(a.Parent.State) == loop.StateAwaitingApproval
}

// Numbers are the issues Approve all labels, in order.
func (a approach) Numbers() []int {
	out := make([]int, len(a.Waiting))
	for i, it := range a.Waiting {
		out[i] = it.Number
	}
	return out
}

// List is Numbers as the form posts them, so a press approves only the
// list its confirm named.
func (a approach) List() string {
	ns := make([]string, len(a.Waiting))
	for i, it := range a.Waiting {
		ns[i] = strconv.Itoa(it.Number)
	}
	return strings.Join(ns, ",")
}

// Buttons are Approve all when an issue waits, and Close approach when
// only the parent does.
func (a approach) Buttons() []button {
	if len(a.Waiting) > 0 {
		var ns []string
		for _, n := range a.Numbers()[:min(len(a.Waiting), 2*listClip)] {
			ns = append(ns, fmt.Sprintf("#%d", n))
		}
		list := strings.Join(ns, ", ")
		if n := len(a.Waiting) - 2*listClip; n > 0 {
			list += fmt.Sprintf(" and %d more", n)
		}
		return []button{{Action: actionApproveAll, Label: fmt.Sprintf("Approve all %d", len(a.Waiting)), Numbers: a.List(),
			Confirm: "Approve " + list + " as you? Each gets loop:ready and goes to the builder in this order."}}
	}
	if a.closable() {
		return []button{closeApproach(a.Parent.Number)}
	}
	return nil
}

// closeApproach approves a parent that is only an approach, which closes
// it out of the loop: nothing in it is built.
func closeApproach(n int) button {
	return button{Action: loop.ActionCloseApproach, Label: "Close approach",
		Confirm: fmt.Sprintf("Close #%d as an approach? Nothing in it is built; its sub-issues are approved on their own.", n)}
}

// approachButtons swaps Approve criteria for Close approach on a parent
// that is only an approach: it is never approved for building.
func (b *briefer) approachButtons(it memory.Item, bs []button) []button {
	if b.rereadOf(it) != 0 {
		// Its plan is being written again: nothing in it is approved now.
		return slices.DeleteFunc(slices.Clone(bs), func(x button) bool { return x.Action == loop.ActionApprove })
	}
	if !b.parentOnly(it) {
		return bs
	}
	out := slices.Clone(bs)
	for i, x := range out {
		if x.Action == loop.ActionApprove {
			out[i] = closeApproach(it.Number)
		}
	}
	return out
}
