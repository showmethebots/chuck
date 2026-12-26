package web

// Try it cards (#179): once a feature or a whole plan ships, the inbox asks
// the person to go and look at it themselves. What to look at is intake's
// try_it, written before anything was built and shown on the approval card
// too, so the person can correct it there. A card asks nothing of the loop:
// I checked it and Skip only record the press in chuck's own database
// (tryouts), and nothing reaches GitHub.

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// tryWindow is how long after work ships its Try it card stays: old
// history never fills the inbox, and a card nobody pressed leaves on its own.
const tryWindow = 14 * 24 * time.Hour

// Try it presses, posted as the form's action to the tried route.
const (
	actionChecked loop.DashboardAction = "checked"
	actionSkipped loop.DashboardAction = "skipped"
)

// tryOut is one piece of shipped work worth the person's own look: an
// issue that reached done, or a plan whose parent and parts all finished.
type tryOut struct {
	Item     memory.Item   // the issue, or the plan's parent
	Parts    []memory.Item // a plan's sub-issues, in intake's order
	PR       int           // the merged PR of a single issue, 0 if unknown
	Finished time.Time     // when the last of it reached done, or for a plan finished
	Text     string        // intake's try_it; "" only for a plan intaken before it existed
	Summary  string
}

// tryText is intake's try_it for an issue, and whether it asks for a card.
// A verdict from before try_it existed (nil) asks for one only for a plan,
// since a finished plan is a milestone whatever its intake said; an empty
// one never does.
func tryText(v loop.IntakeVerdict, plan bool) (string, bool) {
	if v.TryIt == nil {
		return "", plan
	}
	t := strings.TrimSpace(*v.TryIt)
	return t, t != ""
}

// tries is a repo's shipped work that waits for the person's look: inside
// the window and with no press recorded.
func (b *briefer) tries(items []memory.Item, now time.Time, answered map[int64]memory.Tryout) []tryOut {
	prs := map[int]int{}
	for _, it := range items {
		if it.Kind == memory.KindPR && it.IssueNumber != 0 && loop.State(it.State) == loop.StateDone {
			prs[it.IssueNumber] = it.Number
		}
	}
	var out []tryOut
	for _, it := range items {
		if it.Kind != memory.KindIssue || b.parents[it.Number] != 0 {
			continue // a part of a plan gets its plan's card
		}
		if _, ok := answered[it.ID]; ok {
			continue
		}
		v, ok := b.intake[it.ID]
		if !ok {
			continue
		}
		t := tryOut{Item: it, Summary: v.Summary}
		if parts := b.children(it); len(parts) > 0 {
			text, want := tryText(v, true)
			if !want {
				continue
			}
			t.Text, t.Parts = text, parts
			finished, ok := planFinished(append([]memory.Item{it}, parts...))
			if !ok {
				continue
			}
			t.Finished = finished
		} else {
			text, want := tryText(v, false)
			if !want || loop.State(it.State) != loop.StateDone {
				continue
			}
			t.Text, t.Finished, t.PR = text, it.StateSince, prs[it.Number]
		}
		if now.Sub(t.Finished) > tryWindow {
			continue
		}
		out = append(out, t)
	}
	return out
}

// planFinished is when the last item of a plan finished, shipped or
// closed, and whether it is one to try: every item finished and at least
// one shipped. The window runs from the last finish, so a plan whose last
// part closed long after an earlier one shipped still gets its card.
func planFinished(all []memory.Item) (last time.Time, ok bool) {
	for _, it := range all {
		st := loop.State(it.State)
		if !st.Terminal() {
			return time.Time{}, false
		}
		if st == loop.StateDone {
			ok = true
		}
		if it.StateSince.After(last) {
			last = it.StateSince
		}
	}
	return last, ok
}

// tryCard is a tryOut's card on the inbox. canAct draws its buttons.
func tryCard(rp memory.Repo, t tryOut, canAct bool) card {
	it := t.Item
	c := card{Kind: kindTry, Repo: rp, Item: it, Since: t.Finished, Title: clip(titleClip, it.Title), Link: ghLink(rp, it),
		Ref: fmt.Sprintf("#%d", it.Number), FollowUp: followUp(rp, it.Number)}
	if c.Title == "" {
		c.Title = fmt.Sprintf("#%d", it.Number)
	}
	c.Why = t.Text
	if len(t.Parts) > 0 {
		c.Ref = fmt.Sprintf("#%d, %d parts", it.Number, len(t.Parts))
		if c.Why == "" {
			c.Why = "Every part of this plan has finished. Its intake came before chuck wrote what to try, so the parts are under Details."
		}
		var shipped, closed int
		for _, x := range append([]memory.Item{it}, t.Parts...) {
			if x.ID == it.ID && x.CriteriaCount == 0 {
				continue // a parent that is only a plan ships nothing itself
			}
			if loop.State(x.State) == loop.StateDone {
				shipped++
			} else {
				closed++
			}
		}
		fact := fmt.Sprintf("%d of %d shipped", shipped, shipped+closed)
		if closed > 0 {
			fact += fmt.Sprintf(", %d closed without shipping", closed)
		}
		c.Facts = append(c.Facts, fact)
		for _, x := range t.Parts {
			c.Detail = append(c.Detail, fmt.Sprintf("#%d %s (%s)", x.Number, clip(titleClip, x.Title), doneNote(x)))
		}
	} else if t.PR != 0 {
		c.Facts = append(c.Facts, fmt.Sprintf("Shipped in PR %d", t.PR))
	}
	if t.Summary != "" {
		c.Detail = append([]string{"chuck's summary:\n\n" + t.Summary}, c.Detail...)
	}
	if canAct {
		c.Acts = []cardButton{
			{button: button{Action: actionChecked, Label: "I checked it"}, Path: "tried",
				Effect: "Clears this card. Nothing changes on GitHub."},
			{button: button{Action: actionSkipped, Label: "Skip"}, Path: "tried",
				Effect: "Clears it without a look. Nothing changes on GitHub."},
		}
	}
	return c
}

// followUp opens a new issue on GitHub that says which shipped work it
// follows up. Everything in it is chuck's own numbers and the repo's name.
func followUp(rp memory.Repo, n int) string {
	q := url.Values{}
	q.Set("title", fmt.Sprintf("Follow-up to #%d", n))
	q.Set("body", fmt.Sprintf("Something is off after #%d shipped:\n\n", n))
	return fmt.Sprintf("https://github.com/%s/%s/issues/new?%s", url.PathEscape(rp.Owner), url.PathEscape(rp.Name), q.Encode())
}

// tryLater is the line a card waiting for approval shows about what chuck
// will ask the person to try once it ships, or "".
func tryLater(v loop.IntakeVerdict, plan bool) string {
	text, want := tryText(v, plan)
	if !want || text == "" {
		return ""
	}
	if plan {
		return "Once every part ships, chuck will ask you to try:\n\n" + text
	}
	return "Once it ships, chuck will ask you to try:\n\n" + text
}

// tried is I checked it or Skip on a Try it card. The item is found by
// path and must have a card right now, worked out the same way the inbox
// works it out; only the press and back=item (an allowlist) come from the
// form. The first press stands.
func (p *Pages) tried(w http.ResponseWriter, r *http.Request) {
	rp, err := p.repoFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n <= 0 {
		http.NotFound(w, r)
		return
	}
	var outcome string
	switch loop.DashboardAction(r.PostFormValue("action")) {
	case actionChecked:
		outcome = memory.TryoutChecked
	case actionSkipped:
		outcome = memory.TryoutSkipped
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	back := "/"
	if r.PostFormValue("back") == "item" {
		back = itemPath(rp, n)
	}
	sess, _ := SessionFrom(r.Context())
	recorded := false
	if rp.Enabled {
		ctx := r.Context()
		items, err := p.Store.Items(ctx, rp.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		b, err := p.briefer(ctx, rp.ID, items)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		answered, err := p.Store.Tryouts(ctx, rp.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		for _, t := range b.tries(items, p.now(), answered) {
			if t.Item.Number != n {
				continue
			}
			if recorded, err = p.Store.RecordTryout(ctx, memory.Tryout{ItemID: t.Item.ID, Outcome: outcome,
				UserID: sess.UserID, Login: sess.Login}, p.now()); err != nil {
				p.fail(w, r, err)
				return
			}
			break
		}
	}
	p.Log.Info("dashboard try it", "outcome", outcome, "repo", rp.Owner+"/"+rp.Name, "number", n,
		"login", sess.Login, "refused", !recorded)
	if !recorded {
		back += "?refused=1"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
