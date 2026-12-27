package loop

import (
	"strings"
	"testing"
)

// conflictedPR is openPR as GitHub reports it once it conflicts with its
// base: mergeable false, mergeable_state dirty.
func conflictedPR() *PRFacts {
	p := openPR()
	p.Conflict = true
	return p
}

func withBuilder(it *Item) *Item {
	it.Builder = "tinker"
	return it
}

// A PR that conflicts with its base goes back to its builder from review,
// awaiting-merge and merging (#172), with its approval withdrawn and
// auto-merge off, or to a human when it has no builder. Unknown and the
// states a merge of the base would not fix change nothing.
func TestConflictSendsThePRBack(t *testing.T) {
	tick := func(pr *PRFacts, active int, run *OpenRun) Input {
		return withFacts(Input{Kind: InputTick}, Facts{ActiveCount: active, PR: pr, OpenRun: run})
	}
	reviewRun := &OpenRun{ID: 7, Stage: "review", Attempt: 1, BaseRef: "main"}
	runRows(t, []row{
		// AC-1: merging, with a builder.
		{name: "merging: back to the builder, approval withdrawn", item: withBuilder(pr(13, 12, StateMerging)),
			in: tick(conflictedPR(), 1, nil), moves: []string{"pr#13:changes-requested"},
			effects: []string{"withdraw_approval:failure", "convert_to_draft", "conflict_comment"},
			reason:  "conflicts with its base branch main at 1111111"},
		// AC-2: awaiting-merge, with a builder and with the WIP full.
		{name: "awaiting-merge: back to the builder, auto-merge off", item: withBuilder(pr(13, 12, StateAwaitingMerge)),
			in: tick(conflictedPR(), 0, nil), moves: []string{"pr#13:changes-requested"},
			effects: []string{"disable_auto_merge", "convert_to_draft", "conflict_comment"},
			reason:  "tinker merges main in and marks the PR ready"},
		{name: "awaiting-merge at the WIP limit: to a human, still a draft", item: withBuilder(pr(13, 12, StateAwaitingMerge)),
			in: tick(conflictedPR(), 1, nil), moves: []string{"pr#13:needs-human"},
			effects: []string{"disable_auto_merge", "convert_to_draft"},
			reason:  "conflicts with its base branch main at 1111111; tinker merges main in and marks the PR ready; the repo is at its WIP limit"},
		// AC-3: review, its open run ended.
		{name: "review: back to the builder, the review run destroyed", item: withBuilder(pr(13, 12, StateReview)),
			in: tick(conflictedPR(), 1, reviewRun), moves: []string{"pr#13:changes-requested"},
			effects: []string{"disable_auto_merge", "destroy_machine", "convert_to_draft", "conflict_comment"},
			reason:  "conflicts with its base branch"},
		// AC-5: no builder.
		{name: "merging with no builder: to a human", item: pr(13, 12, StateMerging),
			in: tick(conflictedPR(), 1, nil), moves: []string{"pr#13:needs-human"},
			effects: []string{"withdraw_approval:failure"}, reason: "conflicts with its base branch main at 1111111; no builder"},
		{name: "awaiting-merge with no builder: to a human", item: pr(13, 12, StateAwaitingMerge),
			in: tick(conflictedPR(), 0, nil), moves: []string{"pr#13:needs-human"},
			effects: []string{"disable_auto_merge"}, reason: "conflicts with its base branch"},
		{name: "review with no builder: to a human, the run destroyed", item: pr(13, 12, StateReview),
			in: tick(conflictedPR(), 1, reviewRun), moves: []string{"pr#13:needs-human"},
			effects: []string{"disable_auto_merge", "destroy_machine"}, reason: "conflicts with its base branch"},
		// AC-6, AC-7: no conflict reported (unknown, blocked, behind,
		// unstable, clean all arrive as Conflict false).
		{name: "merging, no conflict: nothing", item: withBuilder(pr(13, 12, StateMerging)),
			in: tick(openPR(), 1, nil), reason: "nothing to do"},
		{name: "awaiting-merge, no conflict: nothing", item: withBuilder(pr(13, 12, StateAwaitingMerge)),
			in: tick(openPR(), 0, nil), reason: "nothing to do"},
		{name: "review, no conflict: nothing", item: withBuilder(pr(13, 12, StateReview)),
			in: tick(openPR(), 1, reviewRun), reason: "nothing to do"},
		// AC-4: a PR already sent back gets no second comment.
		{name: "changes-requested is not sent back again", item: withBuilder(pr(13, 12, StateChangesRequested)),
			in: tick(conflictedPR(), 1, nil), reason: "waiting for tinker"},
		{name: "needs-human is left alone", item: withBuilder(pr(13, 12, StateNeedsHuman)),
			in: tick(conflictedPR(), 0, nil), reason: "nothing to do"},
		{name: "the store's tick has no PR facts: nothing", item: withBuilder(pr(13, 12, StateMerging)),
			in: tick(nil, 1, nil), reason: "nothing to do"},
		{name: "facts of another PR: nothing", item: withBuilder(pr(14, 12, StateMerging)),
			in: tick(conflictedPR(), 1, nil), reason: "nothing to do"},
	})
}

// The comment effect names the builder, the head and the base, all from
// facts chuck holds; a base name that is not a plain branch name is never
// repeated.
func TestConflictEffectCarriesItsFacts(t *testing.T) {
	p := conflictedPR()
	res := Transition(withBuilder(pr(13, 12, StateMerging)), repo, loopCfg(),
		withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1, PR: p}), now)
	var got *Effect
	for i := range res.Effects {
		if res.Effects[i].Kind == EffectConflict {
			got = &res.Effects[i]
		}
	}
	if got == nil {
		t.Fatalf("no conflict comment in %+v", res.Effects)
	}
	if got.Text != "tinker" || got.SHA != head || got.BaseRef != "main" || got.Item != (Key{KindPR, 13}) || got.State != StateMerging {
		t.Errorf("conflict effect = %+v", *got)
	}

	p.BaseRef = "main`@everyone"
	res = Transition(pr(13, 12, StateMerging), repo, loopCfg(),
		withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1, PR: p}), now)
	if len(res.Changes) != 1 || strings.Contains(res.Changes[0].Reason, "everyone") ||
		!strings.Contains(res.Changes[0].Reason, UnnamedRef) {
		t.Errorf("reason with an odd base = %+v", res.Changes)
	}
}

func TestRefName(t *testing.T) {
	for in, want := range map[string]string{
		"main": "main", "release/1.2_x-y": "release/1.2_x-y", "": UnnamedRef,
		"a b": UnnamedRef, "x`y": UnnamedRef, "<b>": UnnamedRef, "@here": UnnamedRef,
		strings.Repeat("a", 101): UnnamedRef,
	} {
		if got := RefName(in); got != want {
			t.Errorf("RefName(%q) = %q, want %q", in, got, want)
		}
	}
}
