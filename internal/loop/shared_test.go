package loop

import (
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

// sharedRepo has two builders on one App (the minions share smtb-builder),
// told apart only by their branch prefixes.
var sharedRepo = Repo{FullName: "showmethebots/chuck", Humans: []int64{human},
	Builders: []config.Builder{
		{Name: "usher", AppID: 41, BotID: tinkerBot, BranchPrefix: "builders/usher/"},
		{Name: "tinker", AppID: 41, BotID: tinkerBot, BranchPrefix: "builders/tinker/"},
	}}

func sharedCfg() *config.Loop {
	cfg := loopCfg()
	cfg.Builders = []string{"tinker", "usher"}
	return cfg
}

func onBranch(ref string) func(*Facts) {
	return func(f *Facts) { f.PR.HeadRef = ref }
}

func TestSharedAppHandoffGoesToTheBranchsBuilder(t *testing.T) {
	res := Transition(nil, sharedRepo, sharedCfg(), handoffInput("ready_for_review", nil, onBranch("builders/tinker/12-feat-thing")), now)
	if len(res.Changes) != 2 || res.Changes[1].To != StateReview || res.Changes[1].Builder != "tinker" {
		t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
	}
}

func TestSharedAppHandoffRefusals(t *testing.T) {
	for _, c := range []struct{ name, ref, want string }{
		// The issue is tinker's; a PR on usher's branch is usher's, so it is
		// not tinker's handoff even though the same bot sent it.
		{"the other builder's branch", "builders/usher/12-feat-thing", "#12 is not assigned to usher"},
		{"no builder's branch", "main-copy", "not sent by a builder"},
		{"a bare prefix", "builders/tinker/", "not sent by a builder"},
		{"a lookalike prefix", "builders/tinkerer/12", "not sent by a builder"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := Transition(nil, sharedRepo, sharedCfg(), handoffInput("ready_for_review", nil, onBranch(c.ref)), now)
			if len(res.Changes) != 0 || len(res.Effects) != 0 {
				t.Fatalf("changes %+v effects %+v", res.Changes, res.Effects)
			}
			if !strings.Contains(res.Reason, c.want) {
				t.Errorf("reason %q; want %q", res.Reason, c.want)
			}
		})
	}
	// Unread, the PR names no branch: no builder of a shared bot is picked.
	res := Transition(nil, sharedRepo, sharedCfg(), handoffInput("ready_for_review", nil, func(f *Facts) { f.PR = nil }), now)
	if len(res.Changes) != 0 || !strings.Contains(res.Reason, "not sent by a builder") {
		t.Errorf("unread PR: changes %+v (%s)", res.Changes, res.Reason)
	}
}

func TestSharedAppLaterRound(t *testing.T) {
	res := Transition(builderItem(StateChangesRequested), sharedRepo, sharedCfg(), laterRoundIn(1, nil, onBranch("builders/tinker/12-feat-thing")), now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateReview {
		t.Fatalf("changes %+v (%s)", res.Changes, res.Reason)
	}
	res = Transition(builderItem(StateChangesRequested), sharedRepo, sharedCfg(), laterRoundIn(1, nil, onBranch("builders/usher/12-feat-thing")), now)
	if len(res.Changes) != 0 || !strings.Contains(res.Reason, "PR #13 is not assigned to usher") {
		t.Errorf("other builder's branch: changes %+v (%s)", res.Changes, res.Reason)
	}
}

func TestSharedAppPushByTheAssignedBuilder(t *testing.T) {
	push := withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) {
		w.SHA, w.BaseRef, w.SenderID = newHead, "main", tinkerBot
	}), func() Facts {
		p := builderPR()
		p.HeadSHA, p.HeadRef = newHead, "builders/tinker/12-feat-thing"
		return Facts{ActiveCount: 1, PR: p}
	}())
	res := Transition(builderItem(StateReview), sharedRepo, sharedCfg(), push, now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateChangesRequested {
		t.Fatalf("assigned builder's push: changes %+v (%s)", res.Changes, res.Reason)
	}
	// The same bot pushing to a PR no builder of it was assigned is no
	// builder's push.
	item := builderItem(StateReview)
	item.Builder = "forge"
	res = Transition(item, sharedRepo, sharedCfg(), push, now)
	if len(res.Changes) != 1 || res.Changes[0].To != StateNeedsHuman {
		t.Errorf("unassigned: changes %+v (%s)", res.Changes, res.Reason)
	}
}
