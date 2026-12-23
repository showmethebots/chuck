package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

const (
	approvedBody = "- [ ] AC-1: the page greets the visitor\n- [ ] AC-2: it says goodbye"
	editedBody   = "- [ ] AC-1: anything at all"
)

// Approving, by label or by button, records the body; an edit afterwards
// changes nothing validate checks.
func TestApprovalRecordsTheCriteria(t *testing.T) {
	for _, c := range []struct {
		name    string
		approve func(*fixture, memory.Item)
	}{
		{"label", func(fx *fixture, _ memory.Item) {
			// The delivery's body counts, not the issue as read later.
			fx.gh.issue(12).body = editedBody
			fx.deliver("issues", "labeled", fmt.Sprintf(
				`"issue":{"number":12,"title":"t","body":%q},"label":{"name":%q},"sender":{"id":%d,"login":"x"}`,
				approvedBody, loop.LabelReady, human))
		}},
		{"dashboard", func(fx *fixture, it memory.Item) {
			fx.gh.issue(12).body = approvedBody
			if _, err := fx.e.Act(fx.ctx, fx.repo.ID, it.Kind, it.Number,
				loop.DashboardInput{Action: loop.ActionApprove, Actor: "x", ActorID: human}); err != nil {
				fx.t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.discover()
			c.approve(fx, fx.seed(memory.KindIssue, 12, 0, string(loop.StateAwaitingApproval)))
			it := fx.item(memory.KindIssue, 12)
			if !it.Approved || it.Criteria != approvedBody {
				t.Fatalf("approved %v, criteria %q; want the approved body", it.Approved, it.Criteria)
			}

			fx.gh.issue(12).body = editedBody
			fx.gh.openPR(13, 12)
			pr := fx.seed(memory.KindPR, 13, 12, string(loop.StateValidating))
			rc, err := fx.e.openRepo(fx.ctx, fx.repo)
			if err != nil {
				t.Fatal(err)
			}
			f, err := fx.e.facts(fx.ctx, rc, &pr, loop.Input{Kind: loop.InputVerdict})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"AC-1", "AC-2"}; !slices.Equal(f.IssueCriteria, want) {
				t.Errorf("validate checks %v; want %v", f.IssueCriteria, want)
			}
		})
	}
}

// An item approved before chuck recorded bodies still reads the live issue.
func TestCriteriaWithoutARecordedApproval(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 12, 0, string(loop.StateInPR))
	fx.gh.issue(12).body = editedBody
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fx.e.criteriaBody(fx.ctx, rc, 12)
	if err != nil || got != editedBody {
		t.Fatalf("body %q, err %v; want the live issue", got, err)
	}
}

// A lost loop:ready delivery is replayed by the tick, which records the
// issue as it reads it then.
func TestTickReplayRecordsTheCriteria(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 12, 0, string(loop.StateAwaitingApproval))
	fx.gh.issue(12).body = approvedBody
	fx.now = fx.now.Add(time.Minute)
	fx.gh.labelBy(12, loop.LabelReady, human)
	fx.tick()
	if it := fx.item(memory.KindIssue, 12); !it.Approved || it.Criteria != approvedBody {
		t.Fatalf("state %s, approved %v, criteria %q", it.State, it.Approved, it.Criteria)
	}
}

// A body edited after the label is not the one the human approved.
func TestTickReplayRefusesAnEditedBody(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 12, 0, string(loop.StateAwaitingApproval))
	fx.now = fx.now.Add(time.Minute)
	fx.gh.labelBy(12, loop.LabelReady, human)
	fx.gh.issue(12).body, fx.gh.issue(12).edited = editedBody, fx.now.Add(time.Minute)
	fx.tick()
	if it := fx.item(memory.KindIssue, 12); it.Approved || it.State != string(loop.StateAwaitingApproval) {
		t.Fatalf("state %s, approved %v; want it to wait for a new approval", it.State, it.Approved)
	}
}

// A person taking loop:ready off a ready issue sends it back to wait for
// approval (#104). chuck's own label sync, or anyone not in humans, takes
// nothing back, and a removal that cannot matter costs no GitHub read.
func TestRemovingTheReadyLabelWithdrawsTheApproval(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 12, 0, string(loop.StateReady))
	if w := fx.deliver("issues", "unlabeled", labeled(12, loop.LabelIntake, human)); !strings.Contains(w.Result, "only a person") {
		t.Fatalf("another label: %q", w.Result)
	}
	if w := fx.deliver("issues", "unlabeled", labeled(12, loop.LabelReady, stranger)); !strings.Contains(w.Result, "only a person") {
		t.Fatalf("a stranger: %q", w.Result)
	}
	if it := fx.item(memory.KindIssue, 12); it.State != string(loop.StateReady) {
		t.Fatalf("state %s after removals that do not count", it.State)
	}
	if w := fx.deliver("issues", "unlabeled", labeled(12, loop.LabelReady, human)); !strings.Contains(w.Result, "awaiting-approval") {
		t.Fatalf("a person: %q", w.Result)
	}
	if it := fx.item(memory.KindIssue, 12); it.State != string(loop.StateAwaitingApproval) {
		t.Fatalf("state %s, want awaiting-approval", it.State)
	}
}

// A parent split into sub-issues with no criteria of its own is an
// approach (#113): approving it, by label or button, closes it out of the
// loop and makes nothing ready.
func TestAParentWithNoCriteriaIsClosedNotBuilt(t *testing.T) {
	for _, c := range []struct {
		name    string
		approve func(*fixture, memory.Item)
	}{
		{"label", func(fx *fixture, _ memory.Item) {
			fx.deliver("issues", "labeled", fmt.Sprintf(
				`"issue":{"number":12,"title":"t","body":"the approach"},"label":{"name":%q},"sender":{"id":%d,"login":"x"}`,
				loop.LabelReady, human))
		}},
		{"dashboard", func(fx *fixture, it memory.Item) {
			if _, err := fx.e.Act(fx.ctx, fx.repo.ID, it.Kind, it.Number,
				loop.DashboardInput{Action: loop.ActionApprove, Actor: "x", ActorID: human}); err != nil {
				fx.t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.discover()
			it := fx.seed(memory.KindIssue, 12, 0, string(loop.StateAwaitingApproval))
			fx.gh.issue(12).body = "The approach, split into #20 and #21."
			fx.gh.issue(12).subs = []int{20, 21}
			c.approve(fx, it)
			if got := fx.item(memory.KindIssue, 12); got.State != string(loop.StateClosed) || got.Approved {
				t.Fatalf("state %s, approved %v; want it closed, not approved", got.State, got.Approved)
			}
		})
	}
}

// Close approach reads the issue as GitHub has it now, and never approves
// for building what the dashboard took for an approach (#113).
func TestCloseApproachChecksGitHubNow(t *testing.T) {
	for _, c := range []struct {
		name  string
		body  string
		subs  []int
		state loop.State
	}{
		{"an approach", "The approach.", []int{20, 21}, loop.StateClosed},
		{"criteria added since", "- [ ] AC-1: build me", []int{20}, loop.StateAwaitingApproval},
		{"sub-issues gone", "The approach.", nil, loop.StateAwaitingApproval},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.discover()
			it := fx.seed(memory.KindIssue, 12, 0, string(loop.StateAwaitingApproval))
			fx.gh.issue(12).body = c.body
			fx.gh.issue(12).subs = c.subs
			if _, err := fx.e.Act(fx.ctx, fx.repo.ID, it.Kind, it.Number,
				loop.DashboardInput{Action: loop.ActionCloseApproach, Actor: "x", ActorID: human}); err != nil {
				t.Fatal(err)
			}
			if got := fx.item(memory.KindIssue, 12); got.State != string(c.state) || got.Approved {
				t.Fatalf("state %s, approved %v; want %s, not approved", got.State, got.Approved, c.state)
			}
		})
	}
}
