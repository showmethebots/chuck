package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// titleReads bounds one tick's title reads for a repo, separately for
// backfills and rereads, so neither can starve the other.
const titleReads = 50

// fetchText reads an issue's or PR's title, and from its body the criteria count
// and superseded tests. All are for display, so
// a failed read returns "" and the tick tries again.
func (e *Engine) fetchText(ctx context.Context, rc *repoCtx, number int) (title string, criteria int, superseded string) {
	is, err := rc.api.GetIssue(ctx, number)
	if err != nil {
		e.Log.Warn("read title", "repo", rc.loop.FullName, "number", number, "err", err.Error())
		return "", 0, ""
	}
	return is.Title, len(loop.IssueCriteria(is.Body)), supersededBy(is.Body)
}

// syncTitles backfills the items with no title, then rereads those waiting
// on a person, in case an edit's delivery never came.
func (e *Engine) syncTitles(ctx context.Context, rc *repoCtx, items []memory.Item) {
	var empty, waiting []memory.Item
	for _, it := range items {
		switch {
		case it.Title == "":
			empty = append(empty, it)
		case waitsOnAPerson(loop.State(it.State)):
			waiting = append(waiting, it)
		}
	}
	// Backfills that keep failing go last.
	slices.SortStableFunc(empty, func(a, b memory.Item) int { return e.titleFails[a.ID] - e.titleFails[b.ID] })
	due := empty[:min(len(empty), titleReads)]
	// Rereads take turns, so every waiting item gets one however many wait.
	if n := len(waiting); n > 0 {
		from := e.titleNext[rc.row.ID] % n
		for i := range min(n, titleReads) {
			due = append(due, waiting[(from+i)%n])
		}
		e.titleNext[rc.row.ID] = (from + titleReads) % n
	}
	for _, it := range due {
		if ctx.Err() != nil {
			return
		}
		title, count, superseded := e.fetchText(ctx, rc, it.Number)
		if title == "" {
			e.titleFails[it.ID]++
			continue
		}
		delete(e.titleFails, it.ID)
		if title == it.Title && count == it.CriteriaCount && superseded == it.Superseded {
			continue
		}
		if err := e.Store.SetItemText(ctx, it.ID, title, count, superseded); err != nil {
			e.Log.Error("store title", "item", it.ID, "err", err.Error())
		}
	}
}

func supersededBy(body string) string {
	return strings.Join(loop.SupersedesTargets(body), "\n")
}

func waitsOnAPerson(s loop.State) bool {
	switch s {
	case loop.StateAwaitingApproval, loop.StateNeedsHuman, loop.StateAwaitingMerge, loop.StateAwaitingProdApproval:
		return true
	}
	return false
}

// editTitle stores the title an issues.edited or pull_request.edited
// delivery carries. It works from the signed payload alone, needs no
// GitHub call, and changes nothing the loop decides from.
func (e *Engine) editTitle(ctx context.Context, w memory.Webhook) error {
	if w.Action != "edited" || (w.Event != "issues" && w.Event != "pull_request") ||
		!github.PayloadMatchesEvent(w.Event, w.Payload) {
		return nil
	}
	var p payload
	if err := json.Unmarshal(w.Payload, &p); err != nil {
		return nil
	}
	kind, number, title, body := memory.KindIssue, 0, "", ""
	switch {
	case w.Event == "issues" && p.Issue != nil:
		number, title, body = p.Issue.Number, p.Issue.Title, p.Issue.Body
	case w.Event == "pull_request" && p.PullRequest != nil:
		kind, number, title = memory.KindPR, p.PullRequest.Number, p.PullRequest.Title
	}
	owner, name, _ := strings.Cut(p.Repository.FullName, "/")
	if title == "" {
		return nil
	}
	row, err := e.Store.RepoByName(ctx, owner, name)
	if errors.Is(err, memory.ErrNotFound) {
		return nil
	}
	if err != nil {
		return retry(err)
	}
	if p.Installation.ID != row.InstallationID {
		return nil
	}
	it, err := e.Store.ItemByNumber(ctx, row.ID, kind, number)
	if errors.Is(err, memory.ErrNotFound) {
		return nil
	}
	if err != nil {
		return retry(err)
	}
	if err := e.Store.SetItemText(ctx, it.ID, title, len(loop.IssueCriteria(body)), supersededBy(body)); err != nil {
		return retry(err)
	}
	return nil
}
