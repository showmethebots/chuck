package loop

import (
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

const tinkerBot = int64(4242)

var builderRepo = Repo{FullName: "showmethebots/demos", AppUserID: app, Humans: []int64{human},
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
		w.Number, w.SHA, w.SenderID = 13, head, tinkerBot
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
		f.BuilderPermissions = map[string]string{"tinker": ""}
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
