package web

import (
	"slices"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// waitsFor is what an approved issue waits for before a builder gets it
// (#176).
type waitsFor struct {
	Issues []waitIssue
	Unread string // why chuck cannot tell; a person must fix the body
}

type waitIssue struct {
	Number int
	Merged bool // the loop merged its PR; GitHub may not have closed it yet
}

// afterOf reads only the store, so it lists every issue named: whether one
// is closed only GitHub says.
func afterOf(rp memory.Repo, it memory.Item, items []memory.Item) *waitsFor {
	if s := loop.State(it.State); it.Kind != memory.KindIssue || s != loop.StateReady && s != loop.StateUnstaffed {
		return nil
	}
	d := loop.DependsOn(rp.Owner+"/"+rp.Name, it.Number, it.Criteria)
	if d.Unread == "" && len(d.Issues) == 0 {
		return nil
	}
	w := &waitsFor{Unread: d.Unread}
	for _, n := range d.Issues {
		w.Issues = append(w.Issues, waitIssue{n, slices.ContainsFunc(items, func(o memory.Item) bool {
			if o.Number != n && (o.Kind != memory.KindPR || o.IssueNumber != n) {
				return false
			}
			s := loop.State(o.State)
			return s.OnDev() || s == loop.StateAwaitingProdApproval || s == loop.StateDone
		})})
	}
	return w
}
