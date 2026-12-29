package loop

import (
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

const tinkerBot = int64(4242)

var builderRepo = Repo{FullName: "showmethebots/demos", Humans: []int64{human},
	Builders: []config.Builder{
		{Name: "tinker", AppID: 41, BotID: tinkerBot, BranchPrefix: "tinker/"},
		{Name: "other", AppID: 51, BotID: 5252, BranchPrefix: "other/"},
	}}

func builderPR() *PRFacts {
	return &PRFacts{Number: 13, Open: true, HeadSHA: head, HeadRef: "tinker/12-feat-thing", BaseRef: "main",
		SameRepo: true, AuthorID: tinkerBot, ClosesIssue: true, ChangedFiles: []string{"src/app.ts"}}
}

func assigned(s State) *Item {
	it := issue(12, s)
	it.Builder = "tinker"
	return it
}

func handoffInput(action string, mod func(*WebhookInput), facts func(*Facts)) Input {
	in := webhook("pull_request", action, func(w *WebhookInput) {
		w.Number, w.SHA, w.BaseRef, w.SenderID = 13, head, "main", tinkerBot
		if mod != nil {
			mod(w)
		}
	})
	in.Facts = Facts{ActiveCount: 1, Claims: []int{12}, Linked: assigned(StateBuilding), PR: builderPR()}
	if facts != nil {
		facts(&in.Facts)
	}
	return in
}

func TestHandoffStartsReview(t *testing.T) {
	for _, action := range []string{"ready_for_review", "opened"} {
		t.Run(action, func(t *testing.T) {
			res := Transition(nil, builderRepo, loopCfg(), handoffInput(action, nil, nil), now)
			if len(res.Changes) != 2 {
				t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
			}
			is, p := res.Changes[0], res.Changes[1]
			if is.Item.Number != 12 || is.To != StateInPR || is.Builder != "" {
				t.Errorf("issue change %+v", is)
			}
			if p.Item.ID != 0 || p.Item.Kind != KindPR || p.Item.Number != 13 || p.Item.IssueNumber != 12 ||
				p.To != StateReview || p.Builder != "tinker" {
				t.Errorf("PR change %+v", p)
			}
			var launches []string
			for _, e := range res.Effects {
				if e.Kind == EffectLaunch {
					launches = append(launches, e.Item.Kind+":"+string(e.Stage))
				}
			}
			if !slices.Equal(launches, []string{"pr:review"}) {
				t.Errorf("launches %v; want one review on the PR", launches)
			}
		})
	}
}

func TestHandoffRefusals(t *testing.T) {
	cases := []struct {
		name   string
		action string
		mod    func(*WebhookInput)
		facts  func(*Facts)
		item   *Item
		want   string
	}{
		{"opened as a draft", "opened", func(w *WebhookInput) { w.Draft = true }, nil, nil, "opened as a draft"},
		{"sent by a human", "ready_for_review", func(w *WebhookInput) { w.SenderID = human }, nil, nil, "not sent by a builder"},
		{"sent by chuck's App", "ready_for_review", func(w *WebhookInput) { w.SenderID = app }, nil, nil, "not sent by a builder"},
		{"sent by nobody", "ready_for_review", func(w *WebhookInput) { w.SenderID = 0 }, nil, nil, "not sent by a builder"},
		{"claims nothing", "ready_for_review", nil, func(f *Facts) { f.Claims, f.Linked = nil, nil }, nil, "closes no issue in the loop"},
		{"claims two", "ready_for_review", nil, func(f *Facts) { f.Claims, f.Linked = []int{12, 14}, nil }, nil, "more than one issue"},
		{"PR unread", "ready_for_review", nil, func(f *Facts) { f.PR = nil }, nil, "could not be read"},
		{"another PR", "ready_for_review", nil, func(f *Facts) { f.PR.Number = 99 }, nil, "could not be read"},
		{"second PR", "ready_for_review", nil, func(f *Facts) { f.Linked = assigned(StateInPR) }, nil, "#12 already has a PR in the loop"},
		{"issue not building", "ready_for_review", nil, func(f *Facts) { f.Linked = assigned(StateReady) }, nil, "#12 is ready, not building"},
		{"issue unassigned", "ready_for_review", nil, func(f *Facts) { f.Linked.Builder = "" }, nil, "#12 is not assigned to tinker"},
		{"another builder's issue", "ready_for_review", nil, func(f *Facts) { f.Linked.Builder = "other" }, nil, "#12 is not assigned to tinker"},
		{"other builder sends tinker's PR", "ready_for_review", func(w *WebhookInput) { w.SenderID = 5252 }, nil, nil,
			"#12 is not assigned to other"},
		{"PR closed", "ready_for_review", nil, func(f *Facts) { f.PR.Open = false }, nil, "not open and ready"},
		{"PR back to draft", "ready_for_review", nil, func(f *Facts) { f.PR.Draft = true }, nil, "not open and ready"},
		{"authored by someone else", "ready_for_review", nil, func(f *Facts) { f.PR.AuthorID = human }, nil, "author is not tinker"},
		{"fork", "ready_for_review", nil, func(f *Facts) { f.PR.SameRepo = false }, nil, "head is in a fork"},
		{"wrong prefix", "ready_for_review", nil, func(f *Facts) { f.PR.HeadRef = "other/12" }, nil, `branch "other/12" is not under "tinker/"`},
		{"prefix lookalike", "ready_for_review", nil, func(f *Facts) { f.PR.HeadRef = "tinkerer/12" }, nil, "is not under"},
		{"bare prefix", "ready_for_review", nil, func(f *Facts) { f.PR.HeadRef = "tinker/" }, nil, "is not under"},
		{"other base", "ready_for_review", nil, func(f *Facts) { f.PR.BaseRef = "tinker/base" }, nil, `base "tinker/base" is not "main"`},
		{"no closing line", "ready_for_review", nil, func(f *Facts) { f.PR.ClosesIssue = false }, nil, "does not close #12"},
		{"PR already in the loop", "ready_for_review", nil, nil, pr(13, 12, StateReview), "already in the loop (review)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Transition(c.item, builderRepo, loopCfg(), handoffInput(c.action, c.mod, c.facts), now)
			if len(res.Changes) != 0 || len(res.Effects) != 0 {
				t.Fatalf("changes %+v effects %+v", res.Changes, res.Effects)
			}
			if !strings.Contains(res.Reason, c.want) {
				t.Errorf("reason %q; want %q", res.Reason, c.want)
			}
		})
	}
}

func TestHandoffNamesEveryFailedCheck(t *testing.T) {
	res := Transition(nil, builderRepo, loopCfg(), handoffInput("ready_for_review", nil, func(f *Facts) {
		f.PR.SameRepo, f.PR.BaseRef, f.PR.AuthorID = false, "dev", human
	}), now)
	for _, want := range []string{"author is not tinker", "head is in a fork", `base "dev"`} {
		if !strings.Contains(res.Reason, want) {
			t.Errorf("reason %q; want %q", res.Reason, want)
		}
	}
}

func TestHandoffKeepsWIP(t *testing.T) {
	// building → in-pr frees a slot that the PR's review takes, so a ready
	// item waiting behind it stays ready.
	res := Transition(nil, builderRepo, loopCfg(), handoffInput("ready_for_review", nil, func(f *Facts) {
		f.Ready = []Item{*issue(20, StateReady)}
		f.BuilderPermissions, f.Doctor = map[string]string{"tinker": ""}, &DoctorResult{}
	}), now)
	for _, c := range res.Changes {
		if c.Item.Number == 20 {
			t.Errorf("started #20 with no free slot: %+v", c)
		}
	}
}

func TestClosedIssues(t *testing.T) {
	cases := map[string][]int{
		"Closes #12":                           {12},
		"closes #12, fixes #14\nResolves: #12": {12, 14},
		"Refs #12":                             nil,
		"Closes #0":                            nil,
		"closes showmethebots/other#12":        nil,
		"Fixed #7 and resolved #8":             {7, 8},
	}
	for body, want := range cases {
		if got := ClosedIssues(body); !slices.Equal(got, want) {
			t.Errorf("ClosedIssues(%q) = %v; want %v", body, got, want)
		}
	}
}

func builderItem(s State) *Item {
	it := pr(13, 12, s)
	it.Builder = "tinker"
	return it
}

func reviewIn(sha string, findings int) Input {
	return withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted", ReviewedSHA: sha,
		CommentURL: "https://github.com/showmethebots/demos/pull/13#issuecomment-77", FindingsCount: findings}}), Facts{ActiveCount: 1, PR: builderPR()})
}

func effectKinds(res Result) []string {
	var out []string
	for _, e := range res.Effects {
		k := string(e.Kind)
		if e.Kind == EffectLaunch {
			k += ":" + string(e.Stage)
		}
		out = append(out, k)
	}
	return out
}

func TestBuilderReviewFindingsRequestChanges(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		want string
	}{
		{"findings on the head", reviewIn(head, 2), "2 findings; tinker fixes them"},
		{"head moved since launch", reviewIn(newHead, 0), "mark ready when done"},
		{"head moved, with findings", reviewIn(newHead, 3), "mark ready when done"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Transition(builderItem(StateReview), builderRepo, loopCfg(), c.in, now)
			if len(res.Changes) != 1 || res.Changes[0].To != StateChangesRequested {
				t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
			}
			if !strings.Contains(res.Changes[0].Reason, c.want) {
				t.Errorf("reason %q; want %q", res.Changes[0].Reason, c.want)
			}
			got := effectKinds(res)
			if !slices.Equal(got, []string{"state_label", "convert_to_draft"}) {
				t.Errorf("effects %v; want the label and convert_to_draft only (no launch, no chuck/loop status)", got)
			}
		})
	}
}

func TestReviewOfAPRWithNoBuilder(t *testing.T) {
	// A PR with no builder (one chuck built before #73) has no one to fix
	// findings: chuck never pushes, so a human takes it.
	res := Transition(pr(13, 12, StateReview), builderRepo, loopCfg(), reviewIn(head, 2), now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateNeedsHuman {
		t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
	}
	res = Transition(pr(13, 12, StateReview), builderRepo, loopCfg(), reviewIn(newHead, 0), now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateReview {
		t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
	}
}

func laterRoundIn(rounds int, mod func(*WebhookInput), facts func(*Facts)) Input {
	in := handoffInput("ready_for_review", mod, func(f *Facts) {
		f.Claims, f.Linked = nil, nil
		f.Attempts = map[config.Stage]int{config.StageReview: rounds}
		if facts != nil {
			facts(f)
		}
	})
	return in
}

func TestLaterRoundStartsReview(t *testing.T) {
	res := Transition(builderItem(StateChangesRequested), builderRepo, loopCfg(), laterRoundIn(2, nil, nil), now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateReview || res.Changes[0].Item.Number != 13 {
		t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
	}
	if got := effectKinds(res); !slices.Contains(got, "launch:review") {
		t.Errorf("effects %v; want a review launch", got)
	}
}

func TestLaterRoundAtTheCapEscalates(t *testing.T) {
	res := Transition(builderItem(StateChangesRequested), builderRepo, loopCfg(), laterRoundIn(3, nil, nil), now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateNeedsHuman {
		t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
	}
	if !strings.Contains(res.Changes[0].Reason, "3 of 3 review rounds") {
		t.Errorf("reason %q", res.Changes[0].Reason)
	}
	if got := effectKinds(res); slices.Contains(got, "launch:review") {
		t.Errorf("launched a review past the cap: %v", got)
	}
}

func TestLaterRoundRefusals(t *testing.T) {
	cases := []struct {
		name  string
		item  *Item
		mod   func(*WebhookInput)
		facts func(*Facts)
		want  string
	}{
		{"PR in review", builderItem(StateReview), nil, nil, "already in the loop (review)"},
		{"PR awaiting merge", builderItem(StateAwaitingMerge), nil, nil, "already in the loop (awaiting-merge)"},
		{"sent by a human", builderItem(StateChangesRequested), func(w *WebhookInput) { w.SenderID = human }, nil, "not sent by a builder"},
		{"sent by chuck's App", builderItem(StateChangesRequested), func(w *WebhookInput) { w.SenderID = app }, nil, "not sent by a builder"},
		{"other builder", builderItem(StateChangesRequested), func(w *WebhookInput) { w.SenderID = 5252 }, nil,
			"PR #13 is not assigned to other"},
		{"no builder on the PR", pr(13, 12, StateChangesRequested), nil, nil, "PR #13 is not assigned to tinker"},
		{"PR unread", builderItem(StateChangesRequested), nil, func(f *Facts) { f.PR = nil }, "could not be read"},
		{"old ready", builderItem(StateChangesRequested), func(w *WebhookInput) { w.SHA = newHead }, nil, "handoff does not match"},
		{"old open", builderItem(StateChangesRequested), func(w *WebhookInput) { w.Action = "opened" }, nil, "already in the loop"},
		{"still a draft", builderItem(StateChangesRequested), nil, func(f *Facts) { f.PR.Draft = true }, "not open and ready"},
		{"retargeted", builderItem(StateChangesRequested), nil, func(f *Facts) { f.PR.BaseRef = "tinker/base" }, `base "tinker/base" is not "main"`},
		{"author changed", builderItem(StateChangesRequested), nil, func(f *Facts) { f.PR.AuthorID = human }, "author is not tinker"},
		{"fork", builderItem(StateChangesRequested), nil, func(f *Facts) { f.PR.SameRepo = false }, "head is in a fork"},
		{"closing line removed", builderItem(StateChangesRequested), nil, func(f *Facts) { f.PR.ClosesIssue = false }, "does not close #12"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Transition(c.item, builderRepo, loopCfg(), laterRoundIn(1, c.mod, c.facts), now)
			if len(res.Changes) != 0 || len(res.Effects) != 0 {
				t.Fatalf("changes %+v effects %+v", res.Changes, res.Effects)
			}
			if !strings.Contains(res.Reason, c.want) {
				t.Errorf("reason %q; want %q", res.Reason, c.want)
			}
		})
	}
}
