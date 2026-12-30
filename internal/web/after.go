package web

import (
	"slices"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// afterOf lists the issues an approved issue waits for before a builder gets
// it (#176), without those whose PR the loop has merged. It reads only the
// store: an issue the loop does not hold stays listed, since only GitHub
// says whether it is closed.
func afterOf(it memory.Item, items []memory.Item) []int {
	if s := loop.State(it.State); it.Kind != memory.KindIssue || s != loop.StateReady && s != loop.StateUnstaffed {
		return nil
	}
	return slices.DeleteFunc(loop.DependsOn(it.Criteria), func(n int) bool {
		return n == it.Number || slices.ContainsFunc(items, func(o memory.Item) bool {
			if o.Number != n && (o.Kind != memory.KindPR || o.IssueNumber != n) {
				return false
			}
			s := loop.State(o.State)
			return s.OnDev() || s == loop.StateAwaitingProdApproval || s == loop.StateDone
		})
	})
}
