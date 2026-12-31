package web

// The home page is an inbox (#132): it opens on what needs a person, one
// card per decision across every repo, and keeps what is moving and what
// shipped on tabs of their own. Each card says why it is the person's,
// what its button does, and what chuck has to say about it, so a press
// never needs another page first. Nothing here decides anything: every
// button is one the item or repo page already offers, posted to the same
// routes, and the transition table still judges each press. The one
// exception is a Try it card's (#179, tryit.go), which moves nothing in
// the loop and only records that the person looked.

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// detailClip bounds a held merge's reason as its holds are read from it,
// and each of intake's questions. Summaries and other reasons are laid
// out and bounded by proseMax (#165).
const detailClip = 1200

// holdsOf is a held merge's holds, one apiece, or nil when reason is not
// a hold.
func holdsOf(reason string) []string {
	held, ok := strings.CutPrefix(reason, holdPrefix)
	if !ok || held == "" {
		return nil
	}
	return strings.Split(held, "; ")
}

// holdPrefix and clarifyPrefix open the reasons loop.Transition writes for
// a held merge and for intake's questions; the inbox lays out what follows.
const (
	holdPrefix    = "waiting for human approval: "
	clarifyPrefix = "intake needs clarification: "
)

// doneShown is how many finished items the Done tab lists.
const doneShown = 30

// Card kinds, shown as the chip on each card and used to order them: the
// one closest to shipping first.
const (
	kindMerge    = "Merge"
	kindDeploy   = "Deploy"
	kindStuck    = "Stuck"
	kindPlan     = "Plan"
	kindCriteria = "Criteria"
	kindStart    = "Start"
	// kindTry asks the person to look at shipped work (#179), after every
	// decision.
	kindTry = "Try it"
)

var kindOrder = map[string]int{kindMerge: 0, kindDeploy: 1, kindStuck: 2, kindStart: 3, kindPlan: 4, kindCriteria: 5, kindTry: 6}

// card is one decision on the inbox. Every string is fixed text, chuck's
// own numbers, or GitHub's or a worker's text clipped and rendered as
// text by html/template.
type card struct {
	Kind   string
	Repo   memory.Repo
	Item   memory.Item // the item its buttons post to
	Ref    string      // "PR 47 for #20", "#10, 3 parts"
	Since  time.Time
	Title  string
	Why    string
	Holds  []string // each hold on a merge, one line apiece, after Why
	Facts  []string
	Asks   []ask // chuck's questions to the person, in full, laid out to read
	Detail []string
	Link   string // the item on GitHub
	Acts   []cardButton
	// Answer offers a text box to answer chuck with something other than
	// its pick (#134), or to send a held PR back with feedback (#154).
	Answer *answerBox
	// Pick turns Asks into a form that answers them all (#163), in
	// place of Answer.
	Pick *pickForm
	// FollowUp, on a Try it card (#179), opens a new GitHub issue that
	// follows up the shipped work.
	FollowUp string
	// PR is what a pull request's card says of the PR itself (#185).
	PR *prView
}

// answerTo is the box that answers chuck's questions on an issue.
func answerTo(effect string) *answerBox {
	return &answerBox{Path: "answer", Field: "answer", Summary: "Answer something else", Label: "Your answer", Button: "Send my answer", Effect: effect}
}

// answerBox is a card's text box: where it posts, its words, and what
// sending it does. All of it is fixed text and chuck's own numbers.
type answerBox struct {
	Path    string // "answer" or "sendback", under the item's path
	Field   string // the form field the text goes in
	Summary string // the fold's label
	Label   string
	Button  string
	Effect  string
}

// cardButton is a button with the one line that says what pressing it
// does. The first of a card's is its primary.
type cardButton struct {
	button
	Effect string
	// Path is the route under the item it posts to: "act" when empty,
	// "tried" for a Try it card's (#179).
	Path string
}

// flowRow is one line of the Moving or Done tab: a link, no button.
type flowRow struct {
	Repo  memory.Repo
	Item  memory.Item
	Title string
	Note  string
	Since time.Time
	Run   int64 // an open run, linked when set
	// Doctor says a check doctor misses holds this issue from a builder
	// (#168); the repo's page says which.
	Doctor bool
	// After is what this issue waits for (#176), nil when nothing.
	After *waitsFor
}

type flowGroup struct {
	Name, Note string
	Rows       []flowRow
}

// tidyRow is a plan whose every part is approved: nothing in it waits on
// the person, so it is not an ask, but its parent stays open until
// someone closes it.
type tidyRow struct {
	Repo   memory.Repo
	Item   memory.Item
	Title  string
	Button button
}

// movingGroups are the Moving tab's groups, in the order a piece of work
// passes through them.
var movingGroups = []struct {
	name, note string
	states     []loop.State
}{
	{"Being read", "chuck's intake", []loop.State{loop.StateIntake}},
	{"Building", "the builder has it", []loop.State{loop.StateBuilding, loop.StateChangesRequested}},
	{"In review", "chuck is reviewing", []loop.State{loop.StateInPR, loop.StateReview}},
	{"Shipping", "merging, checking or deploying", []loop.State{loop.StateMerging, loop.StateMerged, loop.StateValidating, loop.StatePromoting}},
	{"Queued", "approved, oldest first", []loop.State{loop.StateReady}},
	{"Needs a builder", "loop.json names none", []loop.State{loop.StateUnstaffed}},
}

type inbox struct {
	Cards  []card
	Tidy   []tidyRow
	Moving []flowGroup
	Done   []flowRow
	// MovingCount and DoneCount are the tabs' counts.
	MovingCount, DoneCount int
	// ReadOnly counts the repos chuck only watches, folded away.
	ReadOnly int
}

func (p *Pages) home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	repos, err := p.Store.Repos(ctx)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	runs, err := p.Store.OpenRuns(ctx)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	openByItem := map[int64]*memory.Run{}
	for i := range runs {
		openByItem[runs[i].ItemID] = &runs[i]
	}
	var box inbox
	groups := make([]flowGroup, len(movingGroups))
	for i, g := range movingGroups {
		groups[i] = flowGroup{Name: g.name, Note: g.note}
	}
	for _, rp := range repos {
		items, err := p.Store.Items(ctx, rp.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		if !rp.Enabled {
			box.ReadOnly++
		}
		if len(items) == 0 {
			continue
		}
		if err := p.fill(r, &box, groups, rp, items, openByItem); err != nil {
			p.fail(w, r, err)
			return
		}
	}
	for _, g := range groups {
		if len(g.Rows) == 0 {
			continue
		}
		sort.SliceStable(g.Rows, func(i, j int) bool { return g.Rows[i].Since.Before(g.Rows[j].Since) })
		box.Moving = append(box.Moving, g)
		box.MovingCount += len(g.Rows)
	}
	sort.SliceStable(box.Cards, func(i, j int) bool {
		a, b := box.Cards[i], box.Cards[j]
		if kindOrder[a.Kind] != kindOrder[b.Kind] {
			return kindOrder[a.Kind] < kindOrder[b.Kind]
		}
		return a.Since.Before(b.Since)
	})
	sort.SliceStable(box.Done, func(i, j int) bool { return box.Done[i].Since.After(box.Done[j].Since) })
	box.DoneCount = len(box.Done)
	if len(box.Done) > doneShown {
		box.Done = box.Done[:doneShown]
	}
	tab := r.URL.Query().Get("tab")
	if tab != "moving" && tab != "done" {
		tab = "needs"
	}
	spend, err := p.Store.SpendForMonth(ctx, p.now())
	if err != nil {
		p.fail(w, r, err)
		return
	}
	var month float64
	for _, s := range spend {
		month += s.USD
	}
	p.render(w, r, "home", "chuck", map[string]any{"Box": box, "Tab": tab, "Spend": month,
		"Refused": p.refusedNotice(r), "NotApproved": r.URL.Query().Get("approval") == "failed",
		"Answer": answerNotice(r.URL.Query().Get("answer"))})
}

// fill adds one repo's cards and rows to the inbox.
func (p *Pages) fill(r *http.Request, box *inbox, groups []flowGroup, rp memory.Repo, items []memory.Item, openByItem map[int64]*memory.Run) error {
	ctx := r.Context()
	b, err := p.briefer(ctx, rp.ID, items)
	if err != nil {
		return err
	}
	canAct := p.Actions != nil && rp.Enabled
	// GitHub is read only for a repo with a plan to show, since Approve
	// all is checked against what it lists now (#113).
	var live liveIssues
	needLive := false
	for _, it := range items {
		if loop.State(it.State) == loop.StateAwaitingApproval && (len(b.children(it)) > 0 || b.parents[it.Number] != 0) {
			needLive = true
			break
		}
	}
	if needLive && canAct {
		live = p.openIssues(r, rp, items).live
	}
	covered := map[int]bool{}
	held := map[int]string{}
	byNumber := map[int]memory.Item{}
	for _, it := range items {
		if it.Kind == memory.KindIssue {
			byNumber[it.Number] = it
		}
	}
	// Plans first, so their parts are shown inside them and nowhere else.
	for _, it := range items {
		if !canAct {
			break // without GitHub's word there is no Approve all to offer
		}
		a, ok := b.approachOf(rp, it, live)
		if !ok {
			continue
		}
		// A held part is left out of the one yes, so it gets a card of
		// its own that says why.
		for _, x := range a.Held {
			held[x.Number] = fmt.Sprintf("Left out of #%d's one yes: %s.", it.Number, x.Why)
		}
		c, tidy, show := p.planCard(rp, a, b)
		if tidy != nil {
			box.Tidy = append(box.Tidy, *tidy)
		}
		if !show {
			continue
		}
		box.Cards = append(box.Cards, c)
		// Only what the one yes takes is covered: a parent it holds gets a
		// card of its own below, and one with no criteria is skipped there.
		for _, x := range a.Waiting {
			covered[x.Number] = true
		}
	}
	doctorHeld, err := p.doctorHolds(ctx, rp, items)
	if err != nil {
		return err
	}
	for _, it := range items {
		st := loop.State(it.State)
		if st.Terminal() {
			if st == loop.StateDone || st == loop.StateClosed {
				box.Done = append(box.Done, flowRow{Repo: rp, Item: it, Title: titleOf(it, byNumber), Note: doneNote(it), Since: it.StateSince})
			}
			continue
		}
		if waits(it.State) || (it.PendingStage != "" && canAct) {
			// A repo chuck only watches asks nothing of anyone.
			if !rp.Enabled || covered[it.Number] {
				continue
			}
			if st == loop.StateAwaitingApproval && canAct && b.parentOnly(it) {
				continue // a plan: its card or tidy row is above
			}
			if b.rereadOf(it) != 0 {
				continue // its plan is being written again (#169)
			}
			c, err := p.itemCard(ctx, rp, it, b, byNumber, openByItem[it.ID], canAct, held[it.Number])
			if err != nil {
				return err
			}
			box.Cards = append(box.Cards, c)
			continue
		}
		for gi, g := range movingGroups {
			for _, s := range g.states {
				if s != st {
					continue
				}
				row := flowRow{Repo: rp, Item: it, Title: titleOf(it, byNumber), Since: it.StateSince, Note: string(st)}
				row.Doctor = doctorHeld && st == loop.StateReady
				row.After = b.afterOf(rp, it, items)
				if run := openByItem[it.ID]; run != nil {
					row.Run = run.ID
					row.Note = run.Stage + " run"
				}
				if it.Builder != "" && (st == loop.StateBuilding || st == loop.StateChangesRequested) {
					row.Note = it.Builder
					if st == loop.StateChangesRequested {
						row.Note += ", fixing review findings"
					}
				}
				groups[gi].Rows = append(groups[gi].Rows, row)
			}
		}
	}
	// Shipped work worth a look (#179), in a repo that asks things of people.
	if rp.Enabled {
		answered, err := p.Store.Tryouts(ctx, rp.ID)
		if err != nil {
			return err
		}
		for _, t := range b.tries(items, p.now(), answered) {
			box.Cards = append(box.Cards, tryCard(rp, t, canAct))
		}
	}
	return nil
}

// titleOf is an item's title, or for a PR without one, its issue's.
func titleOf(it memory.Item, issues map[int]memory.Item) string {
	t := it.Title
	if t == "" && it.Kind == memory.KindPR {
		t = issues[it.IssueNumber].Title
	}
	if t == "" {
		t = fmt.Sprintf("#%d", it.Number)
	}
	return clip(titleClip, t)
}

func doneNote(it memory.Item) string {
	if loop.State(it.State) == loop.StateClosed {
		return "closed without shipping"
	}
	if it.Kind == memory.KindPR {
		return fmt.Sprintf("PR %d", it.Number)
	}
	return "shipped"
}

func ghLink(rp memory.Repo, it memory.Item) string {
	kind := "issues"
	if it.Kind == memory.KindPR {
		kind = "pull"
	}
	return fmt.Sprintf("https://github.com/%s/%s/%s/%d", rp.Owner, rp.Name, kind, it.Number)
}

// numberList is "#25, #26 and #27".
func numberList(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = fmt.Sprintf("#%d", n)
	}
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// planCard is an approach's card, or its tidy row when all that is left
// of it is closing the parent. show is false when there is no card.
func (p *Pages) planCard(rp memory.Repo, a approach, b *briefer) (c card, tidy *tidyRow, show bool) {
	parent := a.Parent
	title := clip(titleClip, parent.Title)
	if title == "" {
		title = fmt.Sprintf("#%d", parent.Number)
	}
	if len(a.Waiting) == 0 {
		// Held parts have cards of their own; with nothing held either,
		// all that is left is closing the parent.
		if len(a.Held) == 0 && a.closable() {
			return card{}, &tidyRow{Repo: rp, Item: parent, Title: title, Button: closeApproach(parent.Number)}, false
		}
		return card{}, nil, false
	}
	// Only the parent is left, with criteria of its own: that is a
	// criteria decision about the parent, not a plan.
	if len(a.Waiting) == 1 && a.Waiting[0].Number == parent.Number {
		return card{}, nil, false
	}
	parts := len(b.children(parent))
	c = card{Kind: kindPlan, Repo: rp, Item: parent, Since: parent.StateSince, Title: title,
		Ref: fmt.Sprintf("#%d, %d parts", parent.Number, parts), Link: ghLink(rp, parent)}
	c.Why = fmt.Sprintf("One yes approves %s, in this order. Nothing in the plan is built until you do.", numberList(a.Numbers()))
	for _, x := range a.Waiting {
		if x.CriteriaCount > 0 {
			c.Facts = append(c.Facts, fmt.Sprintf("#%d: %d criteria", x.Number, x.CriteriaCount))
		} else {
			c.Facts = append(c.Facts, fmt.Sprintf("#%d", x.Number))
		}
		c.Detail = append(c.Detail, fmt.Sprintf("#%d %s", x.Number, clip(titleClip, x.Title)))
	}
	if len(a.Held) > 0 {
		ns := make([]int, len(a.Held))
		for i, h := range a.Held {
			ns[i] = h.Number
		}
		c.Facts = append(c.Facts, fmt.Sprintf("%s left out, on cards of their own", numberList(ns)))
	}
	if a.More > 0 {
		c.Detail = append(c.Detail, fmt.Sprintf("%d more wait past these; press again once these are in.", a.More))
	}
	if a.Summary != "" {
		c.Detail = append(c.Detail, "chuck's summary:\n\n"+b.intake[parent.ID].Summary)
	}
	if l := tryLater(b.intake[parent.ID], true); l != "" {
		c.Detail = append(c.Detail, l)
	}
	if a.ParentOnly {
		c.Detail = append(c.Detail, fmt.Sprintf("#%d has no criteria of its own, so it is never built. Approving its parts here closes it.", parent.Number))
	}
	for _, bt := range a.Buttons() {
		cb := cardButton{button: bt}
		switch bt.Action {
		case actionApproveAll:
			cb.Effect = fmt.Sprintf("One GitHub sign-in, then loop:ready goes on %s as you, in this order.", numberList(a.Numbers()))
		case loop.ActionCloseApproach:
			cb.Effect = fmt.Sprintf("Closes #%d out of the loop. Nothing in it is built.", parent.Number)
		}
		c.Acts = append(c.Acts, cb)
	}
	if len(c.Acts) > 0 && b.planOpen(parent) {
		// Feedback on the plan as a whole (#169): it goes on the parent,
		// and intake writes the plan and its parts again. Once a part is
		// approved, the plan is settled enough that only its own parts
		// take answers.
		c.Answer = &answerBox{Path: "answer", Field: "answer", Summary: "Send feedback on the plan", Label: "What should change",
			Button: "Send my feedback", Effect: fmt.Sprintf("One GitHub sign-in, then your feedback is added to #%d as you. chuck rewrites the plan and its parts from it and asks you again. Nothing is approved.", parent.Number)}
	}
	return c, nil, len(c.Acts) > 0
}

// itemCard is the card of one item that waits on the person.
// held, when set, is why a plan's one yes leaves it out.
func (p *Pages) itemCard(ctx context.Context, rp memory.Repo, it memory.Item, b *briefer, issues map[int]memory.Item, open *memory.Run, canAct bool, held string) (card, error) {
	c := card{Repo: rp, Item: it, Since: it.StateSince, Title: titleOf(it, issues), Link: ghLink(rp, it),
		Ref: fmt.Sprintf("#%d", it.Number)}
	reviewed := ""
	var runs []memory.Run
	if it.Kind == memory.KindPR {
		var err error
		if runs, err = p.Store.AllRunsForItem(ctx, it.ID); err != nil {
			return c, err
		}
		if loop.State(it.State) == loop.StateAwaitingMerge {
			reviewed = reviewedSHAOf(runs)
		}
	}
	reason := ""
	if loop.State(it.State) != loop.StateAwaitingApproval {
		t, err := p.Store.LatestTransition(ctx, it.ID)
		if err != nil {
			return c, err
		}
		// Line breaks are kept so a long reason is laid out (#165).
		reason = clipKeep(proseMax, t.Reason)
	}
	v, hasIntake := b.intake[it.ID]
	if it.Kind == memory.KindPR {
		pv := prViewOf(rp, it, issues, runs)
		var err error
		if pv.Powers, err = p.powersOf(ctx, it); err != nil {
			return c, err
		}
		if pv.Warden, err = p.wardenOf(ctx, it); err != nil {
			return c, err
		}
		c.PR = &pv
		if it.IssueNumber != 0 {
			c.Ref = fmt.Sprintf("PR %d for #%d", it.Number, it.IssueNumber)
		} else {
			c.Ref = fmt.Sprintf("PR %d", it.Number)
		}
	}
	switch loop.State(it.State) {
	case loop.StateAwaitingMerge:
		c.Kind = kindMerge
		c.Why, c.Holds = prStatus(it, reason, *c.PR)
		if reviewed == "" {
			c.Detail = append(c.Detail, "No review of the current head yet, so there is nothing to approve here.")
		}
		if canAct && sendBackable(rp, it) {
			c.Answer = &answerBox{Path: "sendback", Field: "feedback", Summary: "Send it back with feedback", Label: "What should change",
				Button: "Send back to " + it.Builder,
				Effect: fmt.Sprintf("One GitHub sign-in, then your feedback is posted on PR %d as you and %s fixes it. Nothing merges.", it.Number, it.Builder)}
		}
	case loop.StateAwaitingApproval:
		c.Kind = kindCriteria
		switch {
		case len(b.children(it)) > 0:
			var waiting []int
			for _, x := range b.children(it) {
				if loop.State(x.State) == loop.StateAwaitingApproval {
					waiting = append(waiting, x.Number)
				}
			}
			if len(waiting) == 0 {
				c.Why = fmt.Sprintf("Its parts are past approval. Approving sends #%d itself to the builder, with its own %d criteria.", it.Number, it.CriteriaCount)
			} else {
				c.Why = fmt.Sprintf("Approving sends #%d itself to the builder, with its own %d criteria. Parts still waiting: %s, each in the plan or on a card of its own.",
					it.Number, it.CriteriaCount, numberList(waiting))
			}
		case it.CriteriaCount > 0:
			c.Why = fmt.Sprintf("Nothing is built until you pass these %d criteria.", it.CriteriaCount)
		default:
			c.Why = "It has no AC lines; approving sends it to the builder as written."
		}
		if held != "" {
			c.Why = held + " " + c.Why
		}
		if it.CriteriaCount > 0 {
			c.Facts = append(c.Facts, fmt.Sprintf("%d criteria", it.CriteriaCount))
		}
		if parent := b.parents[it.Number]; parent != 0 {
			c.Facts = append(c.Facts, fmt.Sprintf("Part of #%d", parent))
		}
		if it.Superseded != "" {
			tests := strings.Split(it.Superseded, "\n")
			c.Facts = append(c.Facts, fmt.Sprintf("Retires %d tests", len(tests)))
			for _, t := range tests[:min(len(tests), listClip)] {
				c.Detail = append(c.Detail, "Supersedes "+clip(40, t))
			}
		}
		summary := v.Summary
		if !hasIntake {
			summary = b.intake[issues[b.parents[it.Number]].ID].Summary
		}
		if summary != "" {
			c.Detail = append([]string{"chuck's summary:\n\n" + summary}, c.Detail...)
		}
		if hasIntake {
			if l := tryLater(v, len(b.children(it)) > 0); l != "" {
				c.Detail = append(c.Detail, l)
			}
		}
		if canAct && len(b.children(it)) == 0 {
			c.Answer = answerTo(fmt.Sprintf("One GitHub sign-in, then your answer is added to #%d as you. chuck rewrites the criteria from it and asks you again.", it.Number))
		}
	case loop.StateNeedsHuman:
		c.Kind = kindStuck
		c.Why = "chuck stopped and needs you."
		if reason != "" {
			c.Why = "chuck stopped: " + reason
		}
		if c.PR != nil {
			c.Why, _ = prStatus(it, reason, *c.PR)
			if reason != "" && len(c.PR.Checks) > 0 {
				c.Detail = append(c.Detail, "What chuck recorded:\n\n"+reason)
			}
		} else if it.EscalatedFrom != "" {
			c.Facts = append(c.Facts, "Was "+wordsOf(it.EscalatedFrom))
		}
		if canAct && it.Kind == memory.KindIssue && it.EscalatedFrom == string(loop.StateIntake) {
			c.Answer = answerTo(fmt.Sprintf("One GitHub sign-in, then your answer is added to #%d as you and chuck reads the issue again.", it.Number))
		}
		if hasIntake && v.Outcome == "needs_clarification" {
			var asked string
			c.Asks, asked = intakeAsks(v)
			// Questions to answer are choices to tap (#163); the typed
			// answer moves into the form as its note.
			if c.Answer != nil && len(c.Asks) > 0 {
				c.Pick = &pickForm{Asked: asked, Effect: c.Answer.Effect}
				c.Answer = nil
			}
			// The reason repeats the questions; they are laid out below.
			if len(c.Asks) > 0 && strings.HasPrefix(reason, clarifyPrefix) {
				c.Why = "chuck stopped: intake needs your answers before it can write the criteria."
			}
			if n := len(v.Questions) - listClip; n > 0 {
				c.Detail = append(c.Detail, fmt.Sprintf("%d more questions are on the issue.", n))
			}
		}
	case loop.StateAwaitingProdApproval:
		c.Kind = kindDeploy
		c.Why = "It merged and passed its checks. Production waits for you."
		if reason != "" {
			c.Detail = append(c.Detail, "What chuck recorded:\n\n"+reason)
		}
	default:
		c.Kind = kindStart
		c.Why = fmt.Sprintf("chuck holds the %s run until you start it.", it.PendingStage)
		if reason != "" {
			c.Detail = append(c.Detail, "Why:\n\n"+reason)
		}
	}
	if !canAct {
		return c, nil
	}
	for _, bt := range b.approachButtons(it, itemButtons(rp, it, open, reviewed)) {
		if bt.Action == loop.ActionUnapprove {
			continue // a queued item is not an ask; Withdraw is on its page
		}
		c.Acts = append(c.Acts, cardButton{button: bt, Effect: effectOf(bt, it)})
	}
	return c, nil
}

// effectOf is the one line under a button that says what it does.
func effectOf(bt button, it memory.Item) string {
	switch bt.Action {
	case loop.ActionApprove:
		return fmt.Sprintf("One GitHub sign-in, then loop:ready goes on #%d as you and the builder can take it.", it.Number)
	case loop.ActionApproveMerge:
		return "One GitHub sign-in, then your approval of exactly " + shortSHA(bt.SHA) + " goes on the PR as you, chuck/loop turns success and it merges. A later push needs you again."
	case loop.ActionCloseApproach:
		return fmt.Sprintf("Closes #%d out of the loop. Nothing in it is built.", it.Number)
	case loop.ActionRequeue:
		if it.EscalatedFrom == string(loop.StateValidating) {
			return "Runs chuck's after-merge checks again."
		}
		switch loop.State(it.EscalatedFrom) {
		case loop.StateReady:
			return "Puts it back in the queue, still approved."
		case loop.StateBuilding:
			return "Gives it back to its builder, or puts it back in the queue while no slot is free."
		}
		return "Sends it back into the loop where it stopped."
	case loop.ActionCloseOut:
		return "Takes it out of the loop. Nothing more is built or merged."
	case loop.ActionPromote:
		return "Runs the production deploy workflow."
	case loop.ActionRunStage:
		return "Starts the " + bt.Stage + " run now."
	}
	return ""
}
