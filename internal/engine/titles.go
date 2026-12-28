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

// itemText is what chuck shows of an issue or PR: its title, from an
// issue's body the criteria count and superseded tests, and for a PR its
// description and size (#185). All are for display.
type itemText struct {
	title      string
	criteria   int
	superseded string
	pr         *memory.PRText // nil for an issue
}

// fetchText reads an item's text. A failed read returns an empty title and
// the tick tries again.
func (e *Engine) fetchText(ctx context.Context, rc *repoCtx, kind string, number int) itemText {
	if kind == memory.KindPR {
		pr, err := rc.api.PullRequest(ctx, number)
		if err != nil {
			e.Log.Warn("read title", "repo", rc.loop.FullName, "number", number, "err", err.Error())
			return itemText{}
		}
		return itemText{title: pr.Title, criteria: len(loop.IssueCriteria(pr.Body)), superseded: supersededBy(pr.Body),
			pr: &memory.PRText{Body: memory.ClipPRBody(pr.Body), Additions: pr.Additions, Deletions: pr.Deletions, Files: pr.ChangedFiles, Commits: pr.Commits}}
	}
	is, err := rc.api.GetIssue(ctx, number)
	if err != nil {
		e.Log.Warn("read title", "repo", rc.loop.FullName, "number", number, "err", err.Error())
		return itemText{}
	}
	return itemText{title: is.Title, criteria: len(loop.IssueCriteria(is.Body)), superseded: supersededBy(is.Body)}
}

// storeText records t for an item, skipping what has not changed.
func (e *Engine) storeText(ctx context.Context, it memory.Item, t itemText) {
	if t.title != it.Title || t.criteria != it.CriteriaCount || t.superseded != it.Superseded {
		if err := e.Store.SetItemText(ctx, it.ID, t.title, t.criteria, t.superseded); err != nil {
			e.Log.Error("store title", "item", it.ID, "err", err.Error())
		}
	}
	if t.pr != nil && *t.pr != it.PR {
		if err := e.Store.SetPRText(ctx, it.ID, *t.pr); err != nil {
			e.Log.Error("store pr text", "item", it.ID, "err", err.Error())
		}
	}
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
		t := e.fetchText(ctx, rc, it.Kind, it.Number)
		if t.title == "" {
			e.titleFails[it.ID]++
			continue
		}
		delete(e.titleFails, it.ID)
		e.storeText(ctx, it, t)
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
