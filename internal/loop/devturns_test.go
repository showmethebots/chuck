package loop

import (
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
)

// Checking a merged PR takes no WIP slot, and merges take turns on dev
// (#193).

func TestOnlyWorkBeforeTheMergeHoldsASlot(t *testing.T) {
	for _, s := range States {
		want := s == StateBuilding || s == StateReview || s == StateChangesRequested || s == StateMerging
		if s.HoldsSlot() != want {
			t.Errorf("%s holds a slot = %v, want %v", s, s.HoldsSlot(), want)
		}
		onDev := s == StateMerged || s == StateValidating || s == StatePromoting
		if s.OnDev() != onDev {
			t.Errorf("%s on dev = %v, want %v", s, s.OnDev(), onDev)
		}
		if s.Active() != (want || onDev) {
			t.Errorf("%s active = %v", s, s.Active())
		}
	}
}

func TestMergesTakeTurnsOnDev(t *testing.T) {
	autoMerge := loopCfg(func(c *config.Loop) { c.AutoMerge = true })
	held := func() Facts {
		p := openPR()
		p.ChangedFiles = []string{"db/migrations/1.sql"}
		p.LoopStatus = StatusPending
		return Facts{PR: p, ReviewedSHA: head, ReviewedBase: "main", OnDev: []int{9}}
	}
	waiting := func(mod func(*Facts)) Input {
		p := openPR()
		p.LoopStatus = StatusPending
		f := Facts{ActiveCount: 1, PR: p, ReviewedSHA: head, ReviewedBase: "main"}
		if mod != nil {
			mod(&f)
		}
		return withFacts(Input{Kind: InputTick}, f)
	}
	merging := func() *Item { i := pr(13, 12, StateMerging); i.StateSince = now.Add(-time.Hour); return i }
	res := row{name: "review clean while another PR is on dev", item: pr(13, 12, StateReview), cfg: autoMerge,
		in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: openPR(), ReviewSaysClean: true, OnDev: []int{9, 11}}),
		moves: []string{"pr#13:merging"}, effects: []string{"set_status:pending"}, reason: "no risk paths"}.run(t)
	for _, e := range res.Effects {
		if e.Kind == EffectSetStatus && (e.SHA != head || !strings.Contains(e.Text, "waiting for #9 to finish on dev")) {
			t.Errorf("wait status = %+v", e)
		}
	}
	runRows(t, []row{
		{name: "human approval while another PR is on dev", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "approved"; w.SHA = head }), held()),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:pending"}, reason: "merge approved"},
		{name: "merge-only repo never waits", item: pr(13, 12, StateReview), cfg: func() *config.Loop { c := mergeOnlyCfg(t); c.AutoMerge = true; return c }(),
			in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: openPR(), ReviewSaysClean: true, OnDev: []int{9}}),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}},
		{name: "tick: dev still busy", item: merging(), in: waiting(func(f *Facts) { f.OnDev = []int{9} }),
			reason: "waiting for #9 to finish on dev"},
		{name: "tick: dev free merges the reviewed head", item: merging(), cfg: autoMerge, in: waiting(nil),
			effects: []string{"set_status:success", "enable_auto_merge"}, reason: "dev is free"},
		// A wait from a clean review checks the facts that can change
		// again; one a human approved does not.
		{name: "tick: auto_merge turned off while it waited", item: merging(), in: waiting(nil),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"withdraw_approval:failure", "set_status:pending"}, reason: "auto_merge is off"},
		{name: "tick: a check failed while it waited", item: merging(), cfg: autoMerge,
			in:    waiting(func(f *Facts) { f.PR.ChecksFailed = true }),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"withdraw_approval:failure", "set_status:pending"}, reason: "a check on the head failed"},
		{name: "tick: a risk path while it waited", item: merging(), cfg: autoMerge,
			in:    waiting(func(f *Facts) { f.PR.ChangedFiles = []string{".claude/loop.json"} }),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"withdraw_approval:failure", "set_status:pending"}, reason: "risk paths"},
		{name: "tick: a human-approved wait merges even with auto_merge off", item: merging(),
			in:      waiting(func(f *Facts) { f.WaitApproved = true; f.PR.ChangedFiles = []string{".claude/loop.json"} }),
			effects: []string{"set_status:success", "enable_auto_merge"}, reason: "dev is free"},
		{name: "re-check while another PR is on dev", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateValidating; return i }(),
			in: withFacts(dash(ActionRequeue, nil), Facts{PR: mergedPR(), OnDev: []int{9}}), reason: "waiting for #9 to finish on dev"},
		{name: "re-check with dev free", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateValidating; return i }(),
			in: withFacts(dash(ActionRequeue, nil), Facts{PR: mergedPR()}), moves: []string{"pr#13:validating"}, effects: []string{"launch:validate"}},
		{name: "tick: already approved", item: merging(),
			in: waiting(func(f *Facts) { f.PR.LoopStatus = StatusSuccess }), reason: "nothing to do"},
		{name: "tick: head is not the reviewed one", item: merging(),
			in: waiting(func(f *Facts) { f.PR.HeadSHA = newHead }), reason: "nothing to do"},
		{name: "tick: base is not the reviewed one", item: merging(),
			in: waiting(func(f *Facts) { f.ReviewedBase = "dev" }), reason: "nothing to do"},
		{name: "tick: a draft waits for its own event", item: merging(),
			in: waiting(func(f *Facts) { f.PR.Draft = true }), reason: "nothing to do"},
		{name: "tick: a wait past stale_hours goes to a human", item: func() *Item { i := merging(); i.StateSince = now.Add(-100 * time.Hour); return i }(),
			in: waiting(func(f *Facts) { f.OnDev = []int{9} }), moves: []string{"pr#13:needs-human"}, effects: []string{"withdraw_approval:failure"}, reason: "stale"},
	})
}
