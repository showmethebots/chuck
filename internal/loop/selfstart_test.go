package loop

import (
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

const claudeBot = int64(6262)

var selfStartRepo = Repo{FullName: "showmethebots/demos", Humans: []int64{human},
	Builders: []config.Builder{
		{Name: "tinker", AppID: 41, BotID: tinkerBot, BranchPrefix: "tinker/"},
		{Name: "claude", AppID: 61, BotID: claudeBot, BranchPrefix: "claude/", SelfStart: true},
	}}

// selfStartInput is claude's PR #13 closing issue #12, which has no loop item.
func selfStartInput(action string, mod func(*WebhookInput), facts func(*Facts)) Input {
	in := handoffInput(action, func(w *WebhookInput) {
		w.SenderID = claudeBot
		if mod != nil {
			mod(w)
		}
	}, func(f *Facts) {
		f.ActiveCount, f.Claims, f.Linked, f.SelfStartIssue = 0, nil, nil, 12
		f.IssueCriteria = []string{"AC-1"}
		f.BuilderPermissions = map[string]string{"claude": ""}
		f.PR.AuthorID, f.PR.HeadRef = claudeBot, "claude/12-thing"
		if facts != nil {
			facts(f)
		}
	})
	return in
}

func TestSelfStartHandoff(t *testing.T) {
	for _, action := range []string{"ready_for_review", "opened"} {
		t.Run(action, func(t *testing.T) {
			res := Transition(nil, selfStartRepo, selfStartCfg(), selfStartInput(action, nil, nil), now)
			if len(res.Changes) != 2 {
				t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
			}
			is, p := res.Changes[0], res.Changes[1]
			if is.Item.Kind != KindIssue || is.Item.ID != 0 || is.Item.Number != 12 || is.To != StateInPR || is.Builder != "claude" {
				t.Errorf("issue change %+v", is)
			}
			if p.Item.ID != 0 || p.Item.Kind != KindPR || p.Item.Number != 13 || p.Item.IssueNumber != 12 ||
				p.To != StateReview || p.Builder != "claude" {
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

func TestSelfStartRefusals(t *testing.T) {
	cases := []struct {
		name   string
		repo   Repo
		action string
		mod    func(*WebhookInput)
		facts  func(*Facts)
		want   string
	}{
		{"builder without self_start", builderRepo, "ready_for_review", func(w *WebhookInput) { w.SenderID = tinkerBot }, nil,
			"closes no issue in the loop"},
		{"engine found no open issue", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.SelfStartIssue = 0 },
			"closes no issue in the loop"},
		{"a human sends it", selfStartRepo, "ready_for_review", func(w *WebhookInput) { w.SenderID = human }, nil, "not sent by a builder"},
		{"opened as a draft", selfStartRepo, "opened", func(w *WebhookInput) { w.Draft = true }, nil, "opened as a draft"},
		{"PR unread", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR = nil }, "could not be read"},
		{"another PR", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.Number = 99 }, "could not be read"},
		{"authored by someone else", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.AuthorID = human }, "author is not claude"},
		{"outside its lane", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.HeadRef = "tinker/12" }, `branch "tinker/12" is not under "claude/"`},
		{"fork", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.SameRepo = false }, "head is in a fork"},
		{"other base", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.BaseRef = "dev" }, `base "dev" is not "main"`},
		{"no closing line", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.ClosesIssue = false }, "does not close #12"},
		{"PR is a draft", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.PR.Draft = true }, "not open and ready"},
		{"head moved", selfStartRepo, "ready_for_review", func(w *WebhookInput) { w.SHA = "beef" }, nil, "does not match the current head"},
		{"no free WIP slot", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.ActiveCount = 1 }, "WIP limit 1 reached"},
		{"builder not named in loop.json", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.BuilderPermissions = nil }, "has not read claude's App permissions"},
		{"App holds a forbidden permission", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.BuilderPermissions["claude"] = "its App holds statuses: write" }, "builder claude is refused: its App holds statuses: write"},
		{"two loop issues still refused", selfStartRepo, "ready_for_review", nil, func(f *Facts) { f.Claims = []int{12, 14} }, "more than one issue"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Transition(nil, c.repo, selfStartCfg(), selfStartInput(c.action, c.mod, c.facts), now)
			if len(res.Changes) != 0 || len(res.Effects) != 0 {
				t.Fatalf("changes %+v effects %+v", res.Changes, res.Effects)
			}
			if !strings.Contains(res.Reason, c.want) {
				t.Errorf("reason %q; want %q", res.Reason, c.want)
			}
		})
	}
}

// A self_start builder's PR that closes an issue already in the loop takes
// the ordinary handoff: the issue must be building and assigned to it.
func TestSelfStartBuilderStillBoundByAssignment(t *testing.T) {
	res := Transition(nil, selfStartRepo, loopCfg(), selfStartInput("ready_for_review", nil, func(f *Facts) {
		f.SelfStartIssue, f.Claims, f.Linked = 0, []int{12}, assigned(StateReady)
	}), now)
	if len(res.Changes) != 0 || !strings.Contains(res.Reason, "#12 is ready, not building") {
		t.Errorf("changes %+v reason %q", res.Changes, res.Reason)
	}
}

// Validate checks every AC-n of an issue after the merge, so an issue with
// none can start itself only where there is no validate (#89).
func TestSelfStartWithoutCriteria(t *testing.T) {
	none := func(f *Facts) { f.IssueCriteria = nil }
	res := Transition(nil, selfStartRepo, selfStartCfg(), selfStartInput("ready_for_review", nil, none), now)
	if len(res.Changes) != 0 || !strings.Contains(res.Reason, "validates after the merge, and #12 has no AC-n criteria") {
		t.Errorf("a validating repo took an issue with no criteria: %+v (%s)", res.Changes, res.Reason)
	}
	mo := mergeOnlyCfg(t)
	mo.Builders = append(mo.Builders, "claude")
	res = Transition(nil, selfStartRepo, mo, selfStartInput("ready_for_review", nil, none), now)
	if len(res.Changes) != 2 {
		t.Errorf("a merge-only repo refused an issue with no criteria: %s", res.Reason)
	}
}

// selfStartCfg names claude, which loopCfg does not.
func selfStartCfg() *config.Loop {
	return loopCfg(func(c *config.Loop) { c.Builders = []string{"tinker", "claude"} })
}

// A self_start builder the repo's loop.json does not name starts nothing
// there, however clean its PR.
func TestSelfStartNeedsTheRepoToNameTheBuilder(t *testing.T) {
	res := Transition(nil, selfStartRepo, loopCfg(), selfStartInput("ready_for_review", nil, nil), now)
	if len(res.Changes) != 0 || !strings.Contains(res.Reason, "claude is not a builder of this repo") {
		t.Errorf("changes %+v reason %q", res.Changes, res.Reason)
	}
}
