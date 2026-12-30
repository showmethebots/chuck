package loop

import (
	"fmt"
	"go/build"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
)

const (
	human   = int64(40615752)
	app     = int64(9000)
	head    = "1111111111111111111111111111111111111111"
	newHead = "2222222222222222222222222222222222222222"
	merge   = "3333333333333333333333333333333333333333"
)

var now = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

var repo = Repo{FullName: "showmethebots/demos", Humans: []int64{human}}

func loopCfg(mods ...func(*config.Loop)) *config.Loop {
	c := &config.Loop{
		DefaultBranch: "main", WIPLimit: 1, MergeMethod: "SQUASH", Builders: []string{"tinker"},
		AutoAdvance: true, AutoPromote: true, Ratchet: true,
		Limits:    config.Limits{ReviewRounds: 3, StaleHours: 6},
		RiskPaths: []string{"db/migrations/**"},
		Deploy:    config.Deploy{DevURL: "https://dev.example.com", DevWorkflow: "deploy-dev", ProdWorkflow: "deploy-prod"},
		Validate:  config.ValidateConfig{E2ECommand: "npx playwright test", Smoke: []string{"home"}},
	}
	for _, m := range mods {
		m(c)
	}
	return c
}

func issue(n int, s State) *Item {
	return &Item{ID: int64(n), Kind: KindIssue, Number: n, State: s, StateSince: now.Add(-time.Hour)}
}

func pr(n, issueN int, s State) *Item {
	return &Item{ID: int64(100 + n), Kind: KindPR, Number: n, IssueNumber: issueN, State: s, StateSince: now.Add(-time.Hour)}
}

func openPR() *PRFacts {
	return &PRFacts{Number: 13, Open: true, HeadSHA: head, HeadRef: "tinker/12", BaseRef: "main", AuthorID: app, ClosesIssue: true,
		ChangedFiles: []string{"src/app.ts"}}
}

func mergedPR() *PRFacts {
	p := openPR()
	p.Open, p.Merged, p.MergeSHA = false, true, merge
	return p
}

func webhook(event, action string, mod func(*WebhookInput)) Input {
	w := &WebhookInput{Event: event, Action: action, SenderID: human}
	if mod != nil {
		mod(w)
	}
	return Input{Kind: InputWebhook, Webhook: w}
}

// verdict is run 1's verdict. A review run launched against main, the
// base openPR has.
func verdict(stage config.Stage, v *Verdict) Input {
	run := &OpenRun{ID: 1, Stage: stage, Attempt: 1}
	if stage == config.StageReview {
		run.BaseRef = "main"
	}
	return Input{Kind: InputVerdict, Verdict: &VerdictInput{RunID: 1, Stage: stage, Attempt: 1, Verdict: v},
		Facts: Facts{OpenRun: run}}
}

func dash(a DashboardAction, mod func(*DashboardInput)) Input {
	d := &DashboardInput{Action: a, Actor: "cwinters8", ActorID: human}
	if mod != nil {
		mod(d)
	}
	return Input{Kind: InputDashboard, Action: d}
}

// withFacts sets the facts. A verdict keeps its open run unless f names
// another.
// checked is the permission check passing for every builder in loopCfg.
var checked = map[string]string{"tinker": "", "forge": ""}

func withFacts(in Input, f Facts) Input {
	if f.OpenRun == nil {
		f.OpenRun = in.Facts.OpenRun
	}
	in.Facts = f
	return in
}

func reviewClean() *Verdict {
	return &Verdict{Stage: config.StageReview, Outcome: "posted", Review: &ReviewVerdict{Outcome: "posted", ReviewedSHA: head,
		CommentURL: "https://github.com/showmethebots/demos/pull/13#issuecomment-77"}}
}

func validatePass() *Verdict {
	return &Verdict{Stage: config.StageValidate, Outcome: "pass", Validate: &ValidateVerdict{
		Outcome: "pass", TestedSHA: merge,
		Criteria:    []Check{{ID: "AC-1", Result: "pass"}, {ID: "AC-2", Result: "pass"}},
		Regressions: []Check{{Name: "home", Result: "pass"}, {Name: "e2e", Result: "pass"}},
	}}
}

// moves renders a result's changes as "kind#n:to" for comparison.
func moves(r Result) []string {
	var out []string
	for _, c := range r.Changes {
		out = append(out, fmt.Sprintf("%s#%d:%s", c.Item.Kind, c.Item.Number, c.To))
	}
	return out
}

func kinds(r Result) []string {
	var out []string
	for _, e := range r.Effects {
		if e.Kind != EffectStateLabel && e.Kind != EffectMention {
			s := string(e.Kind)
			if e.Stage != "" {
				s += ":" + string(e.Stage)
			}
			if e.Status != "" {
				s += ":" + e.Status
			}
			out = append(out, s)
		}
	}
	return out
}

type row struct {
	name    string
	item    *Item
	in      Input
	cfg     *config.Loop
	moves   []string // nil means no change
	effects []string // non-label, non-mention effects, in order
	reason  string   // substring
}

func (r row) run(t *testing.T) Result {
	t.Helper()
	cfg := r.cfg
	if cfg == nil {
		cfg = loopCfg()
	}
	// Rows that do not test the permission check see it passing; a non-nil
	// empty map means chuck read nothing.
	if r.in.Facts.BuilderPermissions == nil {
		r.in.Facts.BuilderPermissions = checked
	}
	// Likewise doctor passes in rows that do not test it (doctor_test.go).
	if r.in.Facts.Doctor == nil {
		r.in.Facts.Doctor = &DoctorResult{}
	}
	res := Transition(r.item, repo, cfg, r.in, now)
	if got := moves(res); !slices.Equal(got, r.moves) {
		t.Errorf("%s: moves = %v, want %v (reason %q)", r.name, got, r.moves, res.Reason)
	}
	if got := kinds(res); !slices.Equal(got, r.effects) {
		t.Errorf("%s: effects = %v, want %v", r.name, got, r.effects)
	}
	if r.reason != "" && !strings.Contains(res.Reason, r.reason) && !anyReason(res, r.reason) {
		t.Errorf("%s: reason %q lacks %q", r.name, res.Reason, r.reason)
	}
	return res
}

func anyReason(res Result, s string) bool {
	for _, c := range res.Changes {
		if strings.Contains(c.Reason, s) {
			return true
		}
	}
	return false
}

func runRows(t *testing.T, rows []row) {
	for _, r := range rows {
		r.run(t)
	}
}

// One test per row of the spec's transition table, in table order.
func TestTransitionTable(t *testing.T) {
	ac := Facts{IssueCriteria: []string{"AC-1", "AC-2"}}
	runRows(t, []row{
		{name: "intake label by a human", in: webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelIntake; w.Number = 12 }),
			moves: []string{"issue#12:intake"}, effects: []string{"launch:intake"}},
		{name: "dashboard start intake", in: dash(ActionStartIntake, func(d *DashboardInput) { d.Number = 12 }),
			moves: []string{"issue#12:intake"}, effects: []string{"launch:intake"}},
		{name: "intake on an item already in the loop", item: issue(12, StateReady),
			in: webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelIntake; w.Number = 12 }), reason: "already in the loop"},

		{name: "intake ready with criteria", item: issue(12, StateIntake),
			in:    withFacts(verdict(config.StageIntake, &Verdict{Intake: &IntakeVerdict{Outcome: "ready_for_approval", CriteriaIDs: []string{"AC-1"}}}), ac),
			moves: []string{"issue#12:awaiting-approval"}},
		{name: "intake ready with sub-issues", item: issue(12, StateIntake),
			in:    withFacts(verdict(config.StageIntake, &Verdict{Intake: &IntakeVerdict{Outcome: "ready_for_approval", SubIssues: []int{20, 21}}}), Facts{SubIssues: []int{20, 21}}),
			moves: []string{"issue#12:awaiting-approval", "issue#20:awaiting-approval", "issue#21:awaiting-approval"}},
		{name: "intake ready, sub-issue GitHub does not list", item: issue(12, StateIntake),
			in:    withFacts(verdict(config.StageIntake, &Verdict{Intake: &IntakeVerdict{Outcome: "ready_for_approval", SubIssues: []int{20, 3}}}), Facts{SubIssues: []int{20}}),
			moves: []string{"issue#12:needs-human"}, reason: "does not list under this issue: #3"},
		{name: "intake ready, sub-issue already in the loop", item: issue(12, StateIntake),
			in:    withFacts(verdict(config.StageIntake, &Verdict{Intake: &IntakeVerdict{Outcome: "ready_for_approval", SubIssues: []int{20, 21}}}), Facts{SubIssuesKnown: []int{20}, SubIssues: []int{20, 21}}),
			moves: []string{"issue#12:awaiting-approval", "issue#21:awaiting-approval"}},
		{name: "intake needs clarification", item: issue(12, StateIntake),
			in:    verdict(config.StageIntake, &Verdict{Intake: &IntakeVerdict{Outcome: "needs_clarification", Questions: []string{"Which page?"}}}),
			moves: []string{"issue#12:needs-human"}, reason: "Which page?"},
		{name: "intake ready but no criteria in the issue", item: issue(12, StateIntake),
			in:    verdict(config.StageIntake, &Verdict{Intake: &IntakeVerdict{Outcome: "ready_for_approval", CriteriaIDs: []string{"AC-1"}}}),
			moves: []string{"issue#12:needs-human"}, reason: "no AC-n"},

		{name: "ready label by a human", item: issue(12, StateAwaitingApproval),
			in:    withFacts(webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelReady; w.Number = 12 }), Facts{ActiveCount: 1}),
			moves: []string{"issue#12:ready"}},
		{name: "dashboard approve", item: issue(12, StateAwaitingApproval), in: withFacts(dash(ActionApprove, nil), Facts{ActiveCount: 1}),
			moves: []string{"issue#12:ready"}},
		{name: "approve an issue with sub-issues and criteria of its own", item: issue(12, StateAwaitingApproval),
			in:    withFacts(dash(ActionApprove, nil), Facts{ActiveCount: 1, SubIssues: []int{20}, ApprovalBody: ptr("- [ ] AC-1: it works")}),
			moves: []string{"issue#12:ready"}},
		{name: "approve an issue with no sub-issues and no criteria", item: issue(12, StateAwaitingApproval),
			in:    withFacts(dash(ActionApprove, nil), Facts{ActiveCount: 1, ApprovalBody: ptr("plain")}),
			moves: []string{"issue#12:ready"}},
		{name: "ready label by a human on a parent with no criteria", item: issue(12, StateAwaitingApproval),
			in:    withFacts(webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelReady; w.Number = 12 }), Facts{SubIssues: []int{20, 21}, ApprovalBody: ptr("the approach")}),
			moves: []string{"issue#12:closed"}, reason: "approach approved"},
		{name: "dashboard approve of a parent with no criteria", item: issue(12, StateAwaitingApproval),
			in:    withFacts(dash(ActionApprove, nil), Facts{SubIssues: []int{20}, ApprovalBody: ptr("")}),
			moves: []string{"issue#12:closed"}, reason: "each approved on its own"},
		{name: "close an approach", item: issue(12, StateAwaitingApproval),
			in:    withFacts(dash(ActionCloseApproach, nil), Facts{SubIssues: []int{20}, ApprovalBody: ptr("the approach")}),
			moves: []string{"issue#12:closed"}, reason: "approach closed by cwinters8"},
		{name: "close an approach that gained criteria", item: issue(12, StateAwaitingApproval),
			in:     withFacts(dash(ActionCloseApproach, nil), Facts{SubIssues: []int{20}, ApprovalBody: ptr("- [ ] AC-1: build me")}),
			reason: "criteria of its own"},
		{name: "close an approach whose sub-issues are gone", item: issue(12, StateAwaitingApproval),
			in:     withFacts(dash(ActionCloseApproach, nil), Facts{ApprovalBody: ptr("the approach")}),
			reason: "not an approach"},
		{name: "close an approach not waiting", item: issue(12, StateReady),
			in:     withFacts(dash(ActionCloseApproach, nil), Facts{SubIssues: []int{20}, ApprovalBody: ptr("x")}),
			reason: "not awaiting-approval"},
		{name: "an answer sends the issue back to intake", item: issue(12, StateAwaitingApproval), in: dash(ActionReintake, nil),
			moves: []string{"issue#12:intake"}, effects: []string{"launch:intake"}, reason: "answered by cwinters8"},
		{name: "feedback sends a held PR back to its builder", item: func() *Item { i := pr(13, 12, StateAwaitingMerge); i.Builder = "tinker"; return i }(),
			in: dash(ActionSendBack, nil), moves: []string{"pr#13:changes-requested"}, effects: []string{"disable_auto_merge", "convert_to_draft"}, reason: "sent back by cwinters8 with feedback"},
		{name: "feedback on a held PR with the WIP full", item: func() *Item { i := pr(13, 12, StateAwaitingMerge); i.Builder = "tinker"; return i }(),
			in: withFacts(dash(ActionSendBack, nil), Facts{ActiveCount: 1}), moves: []string{"pr#13:needs-human"}, effects: []string{"disable_auto_merge", "convert_to_draft"}, reason: "WIP limit"},
		{name: "ready label removed by a human", item: issue(12, StateReady),
			in:    webhook("issues", "unlabeled", func(w *WebhookInput) { w.Label = LabelReady; w.Number = 12 }),
			moves: []string{"issue#12:awaiting-approval"}, reason: "loop:ready removed"},
		{name: "an issue closed before approval leaves the loop", item: issue(12, StateAwaitingApproval),
			in:    webhook("issues", "closed", func(w *WebhookInput) { w.Number = 12; w.SenderID = 77 }),
			moves: []string{"issue#12:closed"}, reason: "closed on GitHub before it was approved"},
		{name: "an issue closed once approved stays", item: issue(12, StateReady),
			in: webhook("issues", "closed", func(w *WebhookInput) { w.Number = 12 }), reason: "not awaiting-approval"},
		{name: "an issue closed while building stays", item: issue(12, StateBuilding),
			in: webhook("issues", "closed", func(w *WebhookInput) { w.Number = 12 }), reason: "not awaiting-approval"},
		{name: "a person reopening a closed issue starts intake again", item: issue(12, StateClosed),
			in:    webhook("issues", "reopened", func(w *WebhookInput) { w.Number = 12 }),
			moves: []string{"issue#12:intake"}, effects: []string{"launch:intake"}, reason: "reopened on GitHub"},
		{name: "a reopen by a non-human changes nothing", item: issue(12, StateClosed),
			in: webhook("issues", "reopened", func(w *WebhookInput) { w.Number = 12; w.SenderID = 77 }), reason: "non-human"},
		{name: "a reopen of an issue still in the loop changes nothing", item: issue(12, StateAwaitingApproval),
			in: webhook("issues", "reopened", func(w *WebhookInput) { w.Number = 12 }), reason: "not closed"},
		{name: "dashboard withdraws a ready approval", item: issue(12, StateReady), in: dash(ActionUnapprove, nil),
			moves: []string{"issue#12:awaiting-approval"}, reason: "approval withdrawn by"},
		{name: "dashboard withdraws an unstaffed approval", item: issue(12, StateUnstaffed), in: dash(ActionUnapprove, nil),
			moves: []string{"issue#12:awaiting-approval"}},

		{name: "tick starts the oldest ready", item: issue(12, StateReady),
			in:    withFacts(Input{Kind: InputTick}, Facts{Ready: []Item{*issue(12, StateReady), *issue(14, StateReady)}}),
			moves: []string{"issue#12:building"}, effects: []string{"builder_label"}},
		{name: "tick with WIP full", item: issue(12, StateReady),
			in: withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1, Ready: []Item{*issue(12, StateReady)}}), reason: "nothing to do"},

		{name: "review of a sha that is not the head", item: pr(13, 12, StateReview),
			in:    withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted", ReviewedSHA: newHead}}), Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:review"}, effects: []string{"launch:review"}, reason: "but the head is"},
		{name: "review failed", item: pr(13, 12, StateReview),
			in:    withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "failed"}}), Facts{ActiveCount: 1}),
			moves: []string{"pr#13:needs-human"}},
		{name: "review clean, auto_merge off, waits for a human", item: pr(13, 12, StateReview),
			in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "auto_merge is off"},
		{name: "review clean, nothing holds it, merges", item: pr(13, 12, StateReview), cfg: loopCfg(func(c *config.Loop) { c.AutoMerge = true }),
			in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: openPR(), ReviewSaysClean: true}),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}, reason: "no risk paths"},
		{name: "review clean, risk path", item: pr(13, 12, StateReview),
			in: withFacts(verdict(config.StageReview, reviewClean()),
				Facts{ActiveCount: 1, PR: func() *PRFacts { p := openPR(); p.ChangedFiles = []string{"db/migrations/1.sql"}; return p }()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "risk paths db/migrations/1.sql"},
		{name: "review clean, PR not open", item: pr(13, 12, StateReview),
			in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: func() *PRFacts { p := openPR(); p.Open = false; return p }()}),
			moves: []string{"pr#13:needs-human"}, reason: "not open"},
		{name: "review findings with no builder", item: pr(13, 12, StateReview),
			in:    withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted", ReviewedSHA: head, CommentURL: "https://github.com/showmethebots/demos/pull/13#issuecomment-77", FindingsCount: 2}}), Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:needs-human"}, reason: "no builder is assigned"},
		{name: "review findings with a builder", item: func() *Item { i := pr(13, 12, StateReview); i.Builder = "tinker"; return i }(),
			in:    withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted", ReviewedSHA: head, CommentURL: "https://github.com/showmethebots/demos/pull/13#issuecomment-77", FindingsCount: 2}}), Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:changes-requested"}, effects: []string{"convert_to_draft"}, reason: "tinker fixes them"},
		{name: "human push in awaiting-merge", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA = newHead }), Facts{}),
			moves: []string{"pr#13:review"}, effects: []string{"disable_auto_merge", "launch:review", "set_status:pending"}},
		{name: "human push in review", item: pr(13, 12, StateReview),
			in:    withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA = newHead }), Facts{ActiveCount: 1, OpenRun: &OpenRun{ID: 5, Stage: config.StageReview, Attempt: 1}}),
			moves: []string{"pr#13:review"}, effects: []string{"disable_auto_merge", "destroy_machine", "launch:review", "set_status:pending"}},

		{name: "merged from merging", item: pr(13, 12, StateMerging),
			in:    withFacts(webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }), Facts{ActiveCount: 1}),
			moves: []string{"pr#13:merged"}},
		{name: "merge-only repo: merged ends at done, no ratchet", item: pr(13, 12, StateMerging), cfg: mergeOnlyCfg(t),
			in:    withFacts(webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }), Facts{ActiveCount: 1, Linked: issue(12, StateInPR)}),
			moves: []string{"pr#13:done", "issue#12:done"}, reason: "no deploy or validate stage"},
		{name: "merge-only repo: a workflow run for a merged item is skipped", item: pr(13, 12, StateMerged), cfg: mergeOnlyCfg(t),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.SHA = merge
				w.Branch = "main"
				w.RunEvent = "push"
				w.SameRepo = true
				w.Conclusion = "success"
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			reason: "no deploy workflow"},
		{name: "merge-only repo: merge from awaiting-merge is still outside the loop", item: pr(13, 12, StateAwaitingMerge), cfg: mergeOnlyCfg(t),
			in:    withFacts(webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }), Facts{}),
			moves: []string{"pr#13:needs-human"}, reason: "merged outside the loop"},
		{name: "merged from awaiting-merge", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }), Facts{}),
			moves: []string{"pr#13:needs-human"}, reason: "merged outside the loop"},
		{name: "closed before merge", item: pr(13, 12, StateMerging),
			in: webhook("pull_request", "closed", nil), moves: []string{"pr#13:closed"},
			effects: []string{"withdraw_approval:failure"}},
		{name: "human push at round cap", item: pr(13, 12, StateChangesRequested),
			in:    withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA = newHead }), Facts{Attempts: map[config.Stage]int{config.StageReview: 3}}),
			moves: []string{"pr#13:needs-human"}, effects: []string{"disable_auto_merge"}, reason: "3 of 3"},
		{name: "merged outside the loop", item: pr(13, 12, StateReview),
			in:    withFacts(webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }), Facts{ActiveCount: 1, Linked: issue(12, StateInPR)}),
			moves: []string{"pr#13:needs-human", "issue#12:needs-human"}, reason: "merged outside the loop"},
		{name: "closed without merging", item: pr(13, 12, StateReview),
			in:    withFacts(webhook("pull_request", "closed", nil), Facts{ActiveCount: 1, Linked: issue(12, StateInPR)}),
			moves: []string{"pr#13:closed", "issue#12:needs-human"}},

		{name: "deploy-dev success", item: pr(13, 12, StateMerged),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow = "deploy-dev"
				w.SHA = merge
				w.Branch = "main"
				w.RunEvent = "push"
				w.SameRepo = true
				w.Conclusion = "success"
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			moves: []string{"pr#13:validating"}, effects: []string{"launch:validate"}},
		{name: "deploy-dev failure", item: pr(13, 12, StateMerged),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow = "deploy-dev"
				w.SHA = merge
				w.Branch = "main"
				w.RunEvent = "push"
				w.SameRepo = true
				w.Conclusion = "failure"
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			moves: []string{"pr#13:needs-human"}},
		{name: "deploy-dev for another sha", item: pr(13, 12, StateMerged),
			in:     withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) { w.Workflow = "deploy-dev"; w.SHA = head; w.Conclusion = "success" }), Facts{ActiveCount: 1, PR: mergedPR()}),
			reason: "not the merge"},

		{name: "validate clears, auto_promote", item: pr(13, 12, StateValidating),
			in:    withFacts(verdict(config.StageValidate, validatePass()), Facts{ActiveCount: 1, PR: mergedPR(), IssueCriteria: []string{"AC-1", "AC-2"}}),
			moves: []string{"pr#13:promoting"}, effects: []string{"dispatch_workflow"}},
		{name: "validate clears, auto_promote off", item: pr(13, 12, StateValidating), cfg: loopCfg(func(c *config.Loop) { c.AutoPromote = false }),
			in:    withFacts(verdict(config.StageValidate, validatePass()), Facts{ActiveCount: 1, PR: mergedPR(), IssueCriteria: []string{"AC-1", "AC-2"}}),
			moves: []string{"pr#13:awaiting-prod-approval"}},
		{name: "validate clears, risk path", item: pr(13, 12, StateValidating),
			in:    withFacts(verdict(config.StageValidate, validatePass()), Facts{ActiveCount: 1, PR: func() *PRFacts { p := mergedPR(); p.ChangedFiles = []string{"db/migrations/1.sql"}; return p }(), IssueCriteria: []string{"AC-1", "AC-2"}}),
			moves: []string{"pr#13:awaiting-prod-approval"}, reason: "risk paths"},
		{name: "validate misses a criterion", item: pr(13, 12, StateValidating),
			in:    withFacts(verdict(config.StageValidate, validatePass()), Facts{ActiveCount: 1, PR: mergedPR(), IssueCriteria: []string{"AC-1", "AC-2", "AC-3"}}),
			moves: []string{"pr#13:needs-human"}, reason: "AC-3 not reported"},
		{name: "validate undetermined", item: pr(13, 12, StateValidating),
			in: withFacts(verdict(config.StageValidate, func() *Verdict {
				v := validatePass()
				v.Validate.Outcome, v.Validate.Criteria[1].Result = "undetermined", "undetermined"
				return v
			}()), Facts{ActiveCount: 1, PR: mergedPR(), IssueCriteria: []string{"AC-1", "AC-2"}}),
			moves: []string{"pr#13:needs-human"}, reason: "AC-2 undetermined"},
		{name: "validate tested another sha", item: pr(13, 12, StateValidating),
			in: withFacts(verdict(config.StageValidate, func() *Verdict {
				v := validatePass()
				v.Validate.TestedSHA = head
				return v
			}()), Facts{ActiveCount: 1, PR: mergedPR(), IssueCriteria: []string{"AC-1", "AC-2"}}),
			moves: []string{"pr#13:needs-human"}, reason: "not the deployed"},
		{name: "validate skipped a smoke flow", item: pr(13, 12, StateValidating),
			in: withFacts(verdict(config.StageValidate, func() *Verdict {
				v := validatePass()
				v.Validate.Regressions = v.Validate.Regressions[1:]
				return v
			}()), Facts{ActiveCount: 1, PR: mergedPR(), IssueCriteria: []string{"AC-1", "AC-2"}}),
			moves: []string{"pr#13:needs-human"}, reason: "smoke flow home not reported"},

		{name: "approve-prod label by a human", item: pr(13, 12, StateAwaitingProdApproval),
			in:    withFacts(webhook("pull_request", "labeled", func(w *WebhookInput) { w.Label = LabelApproveProd }), Facts{PR: mergedPR()}),
			moves: []string{"pr#13:promoting"}, effects: []string{"dispatch_workflow"}},
		{name: "dashboard promote", item: pr(13, 12, StateAwaitingProdApproval), in: withFacts(dash(ActionPromote, nil), Facts{PR: mergedPR()}),
			moves: []string{"pr#13:promoting"}, effects: []string{"dispatch_workflow"}},

		{name: "deploy-prod success", item: pr(13, 12, StatePromoting),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow = "deploy-prod"
				w.Branch = "main"
				w.RunEvent = "push"
				w.SameRepo = true
				w.SHA = merge
				w.Conclusion = "success"
			}), Facts{ActiveCount: 1, PR: mergedPR(), Linked: issue(12, StateInPR)}),
			moves: []string{"pr#13:done", "issue#12:done"}, effects: []string{"open_ratchet_issue"}},
		{name: "deploy-prod with no branch", item: pr(13, 12, StatePromoting),
			in:     withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) { w.Workflow = "deploy-prod"; w.SHA = merge; w.Conclusion = "success" }), Facts{ActiveCount: 1, PR: mergedPR()}),
			reason: "workflow run on"},
		{name: "deploy-prod from a fork named main", item: pr(13, 12, StatePromoting),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow = "deploy-prod"
				w.Branch = "main"
				w.RunEvent = "pull_request"
				w.SHA = merge
				w.Conclusion = "success"
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			reason: "not a push or dispatch"},
		{name: "deploy-dev pushed from another repository", item: pr(13, 12, StateMerged),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow = "deploy-dev"
				w.Branch = "main"
				w.RunEvent = "push"
				w.SHA = merge
				w.Conclusion = "success"
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			reason: "not a push or dispatch in this repository"},
		{name: "deploy-prod failure", item: pr(13, 12, StatePromoting),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow = "deploy-prod"
				w.Branch = "main"
				w.RunEvent = "push"
				w.SameRepo = true
				w.SHA = merge
				w.Conclusion = "failure"
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			moves: []string{"pr#13:needs-human"}},
		{name: "deploy-prod dispatched for this promotion", item: pr(13, 12, StatePromoting),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow, w.Branch, w.RunEvent, w.SameRepo = "deploy-prod", "main", "workflow_dispatch", true
				w.SHA, w.Conclusion, w.RunCreated = merge, "success", now.Add(-time.Hour+time.Second)
			}), Facts{ActiveCount: 1, PR: mergedPR(), Linked: issue(12, StateInPR)}),
			moves: []string{"pr#13:done", "issue#12:done"}, effects: []string{"open_ratchet_issue"}},
		{name: "deploy-prod dispatched before the promotion", item: pr(13, 12, StatePromoting),
			in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
				w.Workflow, w.Branch, w.RunEvent, w.SameRepo = "deploy-prod", "main", "workflow_dispatch", true
				w.SHA, w.Conclusion, w.RunCreated = merge, "failure", now.Add(-2*time.Hour)
			}), Facts{ActiveCount: 1, PR: mergedPR()}),
			reason: "dispatched run from"},

		{name: "tick on a stale active item", item: func() *Item { i := pr(13, 12, StateReview); i.StateSince = now.Add(-7 * time.Hour); return i }(),
			in: withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1}), moves: []string{"pr#13:needs-human"}, reason: "stale"},
		{name: "tick on a fresh active item", item: pr(13, 12, StateReview), in: withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1}), reason: "nothing to do"},

		{name: "re-queue", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateReview; return i }(),
			in: dash(ActionRequeue, nil), moves: []string{"pr#13:review"}, effects: []string{"launch:review"}},
		{name: "re-queue into a full WIP", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateReview; return i }(),
			in: withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1}), reason: "WIP limit"},
		{name: "check a merged PR again at the WIP limit", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateValidating; return i }(),
			in:    withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1, PR: mergedPR()}),
			moves: []string{"pr#13:validating"}, effects: []string{"launch:validate"}},
		{name: "check a merged PR again past the WIP limit", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateValidating; return i }(),
			in:    withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 3, PR: mergedPR()}),
			moves: []string{"pr#13:validating"}, effects: []string{"launch:validate"}},
		{name: "re-queue to merged at the WIP limit", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateMerged; return i }(),
			in: withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1, PR: mergedPR()}), moves: []string{"pr#13:merged"}},
		{name: "re-queue to review at the WIP limit", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateReview; return i }(),
			in: withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1, PR: openPR()}), reason: "WIP limit 1 reached"},
		{name: "check a merged PR again while its run is open", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateValidating; return i }(),
			in:     withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1, PR: mergedPR(), OpenRun: &OpenRun{ID: 8, Stage: config.StageValidate, Attempt: 1}}),
			reason: "run 8 is still open"},
		{name: "check a merged PR again with an unattributed head", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateValidating; return i }(),
			in:     withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1, PR: mergedPR(), UnattributedHead: head}),
			reason: "waiting for a signed push"},
		{name: "re-queue while a stale run is still open", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateReview; return i }(),
			in: withFacts(dash(ActionRequeue, nil), Facts{OpenRun: &OpenRun{ID: 8, Stage: config.StageReview, Attempt: 1}}), reason: "run 8 is still open"},
		{name: "cancel the stale run from needs-human", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = StateReview; return i }(),
			in: withFacts(dash(ActionCancelRun, nil), Facts{OpenRun: &OpenRun{ID: 8, Stage: config.StageReview, Attempt: 1}}), effects: []string{"destroy_machine"}},
		{name: "close out", item: issue(12, StateNeedsHuman), in: dash(ActionCloseOut, nil), moves: []string{"issue#12:closed"}},
		{name: "cancel run", item: pr(13, 12, StateReview),
			in:    withFacts(dash(ActionCancelRun, nil), Facts{ActiveCount: 1, OpenRun: &OpenRun{ID: 7, Stage: config.StageReview, Attempt: 1}}),
			moves: []string{"pr#13:needs-human"}, effects: []string{"destroy_machine"}, reason: "cancelled by cwinters8"},
		{name: "cancel with no run", item: pr(13, 12, StateReview), in: dash(ActionCancelRun, nil), reason: "no run is open"},
		{name: "cancel the run the page showed", item: pr(13, 12, StateReview),
			in:    withFacts(dash(ActionCancelRun, func(a *DashboardInput) { a.RunID = 7 }), Facts{ActiveCount: 1, OpenRun: &OpenRun{ID: 7, Stage: config.StageReview, Attempt: 1}}),
			moves: []string{"pr#13:needs-human"}, effects: []string{"destroy_machine"}},
		{name: "cancel from a stale page", item: pr(13, 12, StateReview),
			in:     withFacts(dash(ActionCancelRun, func(a *DashboardInput) { a.RunID = 6 }), Facts{ActiveCount: 1, OpenRun: &OpenRun{ID: 7, Stage: config.StageReview, Attempt: 1}}),
			reason: "run 6 is not the open run 7"},

		{name: "anything else", item: issue(12, StateReady), in: webhook("issues", "edited", nil), reason: "no rule for issues.edited"},
	})
}

// A freed slot starts the oldest ready item in the same result.
func TestWIPReleaseStartsOldestReady(t *testing.T) {
	// The merge frees the slot (#193): checking on dev holds none.
	r := row{name: "the merge frees a slot", item: pr(13, 12, StateMerging),
		in: withFacts(webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }),
			Facts{ActiveCount: 1, PR: mergedPR(), Linked: issue(12, StateInPR), Ready: []Item{*issue(20, StateReady), *issue(21, StateReady)}}),
		moves: []string{"pr#13:merged", "issue#20:building"}, effects: []string{"builder_label"}}
	r.run(t)
	// Approving with a free slot and nothing older waiting starts at once.
	res := row{name: "approve into a free slot", item: issue(12, StateAwaitingApproval), in: dash(ActionApprove, nil),
		moves: []string{"issue#12:building"}, effects: []string{"builder_label"}}.run(t)
	// The change carries the state the store still has, so the commit's
	// state check holds.
	if from := res.Changes[0].Item.State; from != StateAwaitingApproval {
		t.Errorf("change from %s; want awaiting-approval", from)
	}
	// With an older ready item, the older one goes first.
	row{name: "approve behind an older ready item", item: issue(12, StateAwaitingApproval),
		in:    withFacts(dash(ActionApprove, nil), Facts{Ready: []Item{*issue(9, StateReady)}}),
		moves: []string{"issue#12:ready", "issue#9:building"}, effects: []string{"builder_label"}}.run(t)
}

func TestSameAttemptRelaunchIgnoresCaps(t *testing.T) {
	row{name: "machine never started at the round cap", item: pr(13, 12, StateReview),
		in: Input{Kind: InputVerdict, Verdict: &VerdictInput{RunID: 4, Stage: config.StageReview, Err: "machine never started", SameAttempt: true},
			Facts: Facts{ActiveCount: 1, Attempts: map[config.Stage]int{config.StageReview: 3}, OpenRun: &OpenRun{ID: 4, Stage: config.StageReview, Attempt: 3}}},
		moves: []string{"pr#13:review"}, effects: []string{"launch:review"}, reason: "same attempt"}.run(t)
}

// Items stored before #73 can sit in sweep, or in building with no builder
// (chuck's own build stage). Neither moves on; a tick hands them to a human.
func TestRetiredStates(t *testing.T) {
	stale := func(i *Item) *Item { i.StateSince = now.Add(-time.Minute); return i }
	runRows(t, []row{
		{name: "tick on sweep", item: stale(pr(13, 12, State("sweep"))), in: Input{Kind: InputTick},
			moves: []string{"pr#13:needs-human"}, reason: "sweep is no longer a loop state"},
		{name: "tick on building with no builder", item: stale(issue(12, StateBuilding)), in: withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1}),
			moves: []string{"issue#12:needs-human"}, reason: "chuck no longer builds"},
		{name: "tick on building with a builder", item: func() *Item { i := stale(issue(12, StateBuilding)); i.Builder = "tinker"; return i }(),
			in: withFacts(Input{Kind: InputTick}, Facts{ActiveCount: 1}), reason: "waiting for tinker"},
		{name: "re-queue from sweep", item: func() *Item { i := pr(13, 12, StateNeedsHuman); i.EscalatedFrom = State("sweep"); return i }(),
			in: dash(ActionRequeue, nil), reason: "sweep is no longer a loop state"},
		{name: "re-queue from building with no builder goes to ready, then a builder",
			item: func() *Item { i := issue(12, StateNeedsHuman); i.EscalatedFrom = StateBuilding; return i }(),
			in:   dash(ActionRequeue, nil), moves: []string{"issue#12:building"}, effects: []string{"builder_label"}},
		{name: "re-queue from building with no builder, no builders", cfg: loopCfg(func(c *config.Loop) { c.Builders = nil }),
			item: func() *Item { i := issue(12, StateNeedsHuman); i.EscalatedFrom = StateBuilding; return i }(),
			in:   dash(ActionRequeue, nil), moves: []string{"issue#12:unstaffed"}},
		{name: "re-queue from building with no slot free goes to ready (#184)",
			item: func() *Item {
				i := issue(12, StateNeedsHuman)
				i.EscalatedFrom, i.Builder = StateBuilding, "tinker"
				return i
			}(),
			in: withFacts(dash(ActionRequeue, nil), Facts{ActiveCount: 1}), moves: []string{"issue#12:ready"}, effects: []string{"builder_unlabel"}},
		{name: "build verdict", item: issue(12, StateBuilding),
			in:     Input{Kind: InputVerdict, Verdict: &VerdictInput{RunID: 1, Stage: config.Stage("build"), Err: "x"}, Facts: Facts{OpenRun: &OpenRun{ID: 1}}},
			reason: "build verdict, but the item is building"},
		{name: "sweep verdict", item: pr(13, 12, State("sweep")),
			in:     Input{Kind: InputVerdict, Verdict: &VerdictInput{RunID: 1, Stage: config.Stage("sweep"), Err: "x"}, Facts: Facts{OpenRun: &OpenRun{ID: 1}}},
			reason: "sweep verdict, but the item is sweep"},
	})
}

func TestLabelsNeedAHumanAndTheRightState(t *testing.T) {
	stranger := func(w *WebhookInput) { w.SenderID = 77 }
	runRows(t, []row{
		{name: "intake label by a stranger", in: webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelIntake; w.Number = 12; stranger(w) }), reason: "non-human"},
		{name: "intake label by chuck's App", in: webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelIntake; w.Number = 12; w.SenderID = app }), reason: "non-human"},
		{name: "ready label by a stranger", item: issue(12, StateAwaitingApproval), in: webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelReady; stranger(w) }), reason: "non-human"},
		{name: "ready label in the wrong state", item: issue(12, StateIntake), in: webhook("issues", "labeled", func(w *WebhookInput) { w.Label = LabelReady }), reason: "not awaiting-approval"},
		{name: "approve-prod by a stranger", item: pr(13, 12, StateAwaitingProdApproval), in: webhook("pull_request", "labeled", func(w *WebhookInput) { w.Label = LabelApproveProd; stranger(w) }), reason: "non-human"},
		{name: "approve-prod in the wrong state", item: pr(13, 12, StateValidating), in: webhook("pull_request", "labeled", func(w *WebhookInput) { w.Label = LabelApproveProd }), reason: "not awaiting-prod-approval"},
		{name: "push by a stranger", item: pr(13, 12, StateAwaitingMerge), in: webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA = newHead; stranger(w) }),
			moves: []string{"pr#13:needs-human"}, effects: []string{"disable_auto_merge"}, reason: "someone other than the builder"},
		{name: "dashboard by a non-human", item: issue(12, StateAwaitingApproval), in: dash(ActionApprove, func(d *DashboardInput) { d.ActorID = 77 }), reason: "non-human"},
		{name: "ready label removed by chuck's App", item: issue(12, StateReady), in: webhook("issues", "unlabeled", func(w *WebhookInput) { w.Label = LabelReady; w.SenderID = app }), reason: "non-human"},
		{name: "ready label removed by a stranger", item: issue(12, StateReady), in: webhook("issues", "unlabeled", func(w *WebhookInput) { w.Label = LabelReady; stranger(w) }), reason: "non-human"},
		{name: "ready label removed once building", item: issue(12, StateBuilding), in: webhook("issues", "unlabeled", func(w *WebhookInput) { w.Label = LabelReady }), reason: "only a ready or unstaffed item"},
		{name: "withdraw once building", item: issue(12, StateBuilding), in: dash(ActionUnapprove, nil), reason: "only a ready or unstaffed item"},
		{name: "withdraw a PR", item: pr(13, 12, StateReview), in: dash(ActionUnapprove, nil), reason: "not a loop issue"},
		{name: "close an approach by a non-human", item: issue(12, StateAwaitingApproval), in: withFacts(dash(ActionCloseApproach, func(d *DashboardInput) { d.ActorID = 77 }), Facts{SubIssues: []int{20}, ApprovalBody: ptr("")}), reason: "non-human"},
		{name: "reintake once approved", item: issue(12, StateReady), in: dash(ActionReintake, nil), reason: "not awaiting-approval"},
		{name: "reintake a PR", item: pr(13, 12, StateAwaitingMerge), in: dash(ActionReintake, nil), reason: "not a loop issue"},
		{name: "send back with no builder", item: pr(13, 12, StateAwaitingMerge), in: dash(ActionSendBack, nil), reason: "no builder"},
		{name: "send back a PR not held", item: func() *Item { i := pr(13, 12, StateMerging); i.Builder = "tinker"; return i }(), in: dash(ActionSendBack, nil), reason: "not awaiting-merge"},
		{name: "send back an issue", item: issue(12, StateAwaitingApproval), in: dash(ActionSendBack, nil), reason: "not a loop pr"},
		{name: "send back by a non-human", item: func() *Item { i := pr(13, 12, StateAwaitingMerge); i.Builder = "tinker"; return i }(),
			in: dash(ActionSendBack, func(d *DashboardInput) { d.ActorID = 77 }), reason: "non-human"},
		{name: "reintake by a non-human", item: issue(12, StateAwaitingApproval), in: dash(ActionReintake, func(d *DashboardInput) { d.ActorID = 77 }), reason: "non-human"},
		{name: "withdraw by a non-human", item: issue(12, StateReady), in: dash(ActionUnapprove, func(d *DashboardInput) { d.ActorID = 77 }), reason: "non-human"},
		{name: "another label removed", item: issue(12, StateReady), in: webhook("issues", "unlabeled", func(w *WebhookInput) { w.Label = LabelIntake }), reason: "no rule"},
	})
}

// A line break in a file name hides no risk path, and makes none (#106).
// The risk paths are this repo's own. The reason shows the name escaped, on
// one line: it is also the text of a commit status.
func TestRiskPathHoldWithALineBreakInTheName(t *testing.T) {
	raw, err := os.ReadFile("../../.claude/loop.json")
	if err != nil {
		t.Fatal(err)
	}
	own, err := config.ParseLoop(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loopCfg(func(c *config.Loop) { c.AutoMerge, c.RiskPaths = true, own.RiskPaths })
	added := func(name string) Input {
		p := openPR()
		p.ChangedFiles = []string{name}
		return withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: p, ReviewSaysClean: true})
	}
	var rows []row
	for name, shown := range map[string]string{
		"deploy/a\nb.sh":             `"deploy/a\nb.sh"`,
		"deploy/a\nb/c.txt":          `"deploy/a\nb/c.txt"`,
		"docs/migrations/a\nb.txt":   `"docs/migrations/a\nb.txt"`,
		"docs/a\nb/migrations/c.txt": `"docs/a\nb/migrations/c.txt"`,
		"deploy/café.sh":             "deploy/café.sh",
	} {
		rows = append(rows, row{name: shown, item: pr(13, 12, StateReview), cfg: cfg, in: added(name),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "waiting for human approval: risk paths " + shown})
	}
	rows = append(rows, row{name: "matched by no risk path as a whole", item: pr(13, 12, StateReview), cfg: cfg, in: added("docs/a.sql\nb.md"),
		moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}, reason: "no risk paths"})
	runRows(t, rows)
}

// The #24 hold: a risk-path PR waits at awaiting-merge with chuck/loop
// pending until a human approves the reviewed head.
func TestRiskPathHold(t *testing.T) {
	risky := func() *PRFacts {
		p := openPR()
		p.ChangedFiles = []string{"src/a.ts", "db/migrations/0002.sql"}
		return p
	}
	held := func() Facts {
		p := risky()
		p.LoopStatus = StatusPending
		return Facts{PR: p, ReviewedSHA: head, ReviewedBase: "main"}
	}
	// Held for findings: chuck/loop is failure, whether or not risk paths
	// are touched too.
	findings := func(files ...string) Facts {
		p := openPR()
		p.ChangedFiles = files
		p.LoopStatus = StatusFailure
		return Facts{PR: p, ReviewedSHA: head, ReviewedBase: "main"}
	}
	runRows(t, []row{
		{name: "risk-path clean review holds pending", item: pr(13, 12, StateReview),
			in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: risky()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "waiting for human approval: risk paths db/migrations/0002.sql"},
		{name: "a rename out of a risk path counts", item: pr(13, 12, StateReview),
			in: withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1,
				PR: func() *PRFacts {
					p := openPR()
					p.ChangedFiles = []string{"old.sql"}
					p.PreviousNames = []string{"db/migrations/1.sql"}
					return p
				}()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}},
		{name: "loop.json is always a risk path", item: pr(13, 12, StateReview),
			in: withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1,
				PR: func() *PRFacts { p := openPR(); p.ChangedFiles = []string{".claude/loop.json"}; return p }()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}},
		{name: "human approval merges the reviewed head", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "approved"; w.SHA = head }), held()),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}, reason: "merge approved"},
		{name: "approve-merge label by a human", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(webhook("pull_request", "labeled", func(w *WebhookInput) { w.Label = LabelApproveMerge; w.SHA = head }), held()),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}},
		{name: "dashboard approve merge", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }), held()),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}},
		{name: "approval of a PR held for findings", item: pr(13, 12, StateAwaitingMerge),
			in:     withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }), findings("db/migrations/0002.sql")),
			reason: "not waiting for approval"},
		{name: "approval of a PR held for findings, no risk path", item: pr(13, 12, StateAwaitingMerge),
			in:     withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "approved"; w.SHA = head }), findings("src/a.ts")),
			reason: "not waiting for approval"},
		{name: "approval with no risk path, pending status", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }),
				Facts{PR: func() *PRFacts { p := openPR(); p.LoopStatus = StatusPending; return p }(), ReviewedSHA: head, ReviewedBase: "main"}),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}},
		{name: "approval of a PR retargeted off the default branch", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }),
				Facts{PR: func() *PRFacts { p := openPR(); p.LoopStatus = StatusPending; p.BaseRef = "release"; return p }(), ReviewedSHA: head, ReviewedBase: "main"}),
			moves: []string{"pr#13:needs-human"}, reason: "is not \"main\""},
		// A builder that retargets to a branch of its own before the
		// review, then back: the review saw only the diff against that
		// branch, so its approval must not merge into main.
		{name: "approval of a PR reviewed against another base", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }),
				Facts{PR: func() *PRFacts { p := openPR(); p.LoopStatus = StatusPending; return p }(), ReviewedSHA: head, ReviewedBase: "builder-stash"}),
			moves: []string{"pr#13:needs-human"}, reason: "review was against base \"builder-stash\""},
		{name: "approval of a review that recorded no base", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }),
				Facts{PR: func() *PRFacts { p := openPR(); p.LoopStatus = StatusPending; return p }(), ReviewedSHA: head}),
			moves: []string{"pr#13:needs-human"}, reason: "review was against base \"\""},
		{name: "approval by a non-human", item: pr(13, 12, StateAwaitingMerge),
			in:     withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "approved"; w.SHA = head; w.SenderID = app }), held()),
			reason: "non-human"},
		{name: "approval for an older sha", item: pr(13, 12, StateAwaitingMerge),
			in:     withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "approved"; w.SHA = newHead }), held()),
			reason: "not the head"},
		{name: "approval of an unreviewed head", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "approved"; w.SHA = newHead }),
				Facts{PR: func() *PRFacts { p := risky(); p.HeadSHA = newHead; return p }(), ReviewedSHA: head, ReviewedBase: "main"}),
			reason: "not reviewed"},
		{name: "changes requested is not approval", item: pr(13, 12, StateAwaitingMerge),
			in:     withFacts(webhook("pull_request_review", "submitted", func(w *WebhookInput) { w.ReviewState = "changes_requested"; w.SHA = head }), held()),
			reason: "not an approval"},
		{name: "late push for an older head is ignored", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA = newHead }), held()), reason: "not for the current head"},
		{name: "push after approval resets to pending", item: pr(13, 12, StateAwaitingMerge),
			in:    withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA, w.BaseRef = newHead, "main" }), func() Facts { f := held(); f.PR.HeadSHA = newHead; return f }()),
			moves: []string{"pr#13:review"}, effects: []string{"disable_auto_merge", "launch:review", "set_status:pending"}},
		{name: "human push at the WIP limit takes no slot", item: pr(13, 12, StateAwaitingMerge),
			in: withFacts(webhook("pull_request", "synchronize", func(w *WebhookInput) { w.SHA, w.BaseRef = newHead, "main" }),
				func() Facts { f := held(); f.PR.HeadSHA = newHead; f.ActiveCount = 1; return f }()),
			moves: []string{"pr#13:needs-human"}, effects: []string{"disable_auto_merge"}, reason: "WIP limit"},
	})
}

// TestNoHumanMerge covers what holds a clean review for a human when the
// repo has auto_merge on, and what sends it back for its base.
func TestNoHumanMerge(t *testing.T) {
	auto := loopCfg(func(c *config.Loop) { c.AutoMerge = true })
	withPR := func(mod func(*PRFacts)) Facts {
		p := openPR()
		if mod != nil {
			mod(p)
		}
		return Facts{ActiveCount: 1, PR: p, ReviewSaysClean: true}
	}
	built := func() *Item { i := pr(13, 12, StateReview); i.Builder = "tinker"; return i }
	skipped := reviewClean()
	skipped.Review.SkillsNotRun = []string{"security-review"}
	otherBase := verdict(config.StageReview, reviewClean())
	otherBase.Facts.OpenRun.BaseRef = "builder-stash"
	runRows(t, []row{
		{name: "clean, no holds", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), withPR(nil)),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}},
		{name: "risk path holds", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), withPR(func(p *PRFacts) { p.ChangedFiles = []string{"db/migrations/1.sql"} })),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "waiting for human approval: risk paths db/migrations/1.sql"},
		{name: "too many files holds", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), withPR(func(p *PRFacts) { p.ChangedFiles, p.TooManyFiles = nil, true })),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "3000"},
		{name: "a skill not run holds", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, skipped), withPR(nil)),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "did not run 1 of its skills"},
		{name: "a comment that does not say clean holds", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "does not say no issues were found"},
		{name: "no comment posted holds", item: built(), cfg: auto,
			in: withFacts(verdict(config.StageReview, func() *Verdict { v := reviewClean(); v.Review.CommentURL = ""; return v }()),
				Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "the review posted no comment of its own"},
		// Docket PR 47: the comment said "No issues found at" the head, but
		// the verdict counted a finding pr-review's bar left out. The
		// builder had nothing to fix, so the PR waits for a human, not for
		// a builder round that only re-reviews the same head.
		{name: "findings a clean comment leaves out hold, not a builder round", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, func() *Verdict { v := reviewClean(); v.Review.FindingsCount = 1; return v }()), withPR(nil)),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"},
			reason: "waiting for human approval: the review counted 1 finding its comment does not list"},
		{name: "findings a clean comment leaves out, no builder", item: pr(13, 12, StateReview), cfg: auto,
			in:    withFacts(verdict(config.StageReview, func() *Verdict { v := reviewClean(); v.Review.FindingsCount = 2; return v }()), withPR(nil)),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"},
			reason: "the review counted 2 findings its comment does not list"},
		// pr-review at a stop condition with nothing High posts nothing but
		// counts what it withheld: no comment, so nothing for a builder.
		{name: "findings with no comment hold, not a builder round", item: built(), cfg: auto,
			in: withFacts(verdict(config.StageReview, func() *Verdict { v := reviewClean(); v.Review.CommentURL = ""; v.Review.FindingsCount = 2; return v }()),
				Facts{ActiveCount: 1, PR: openPR()}),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"},
			reason: "waiting for human approval: the review posted no comment of its own"},
		{name: "a failed check holds", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), withPR(func(p *PRFacts) { p.ChecksFailed = true })),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"}, reason: "a check on the head failed"},
		{name: "every hold is named", item: built(),
			in:    withFacts(verdict(config.StageReview, skipped), withPR(func(p *PRFacts) { p.ChangedFiles = []string{"db/migrations/1.sql"}; p.ChecksFailed = true })),
			moves: []string{"pr#13:awaiting-merge"}, effects: []string{"set_status:pending"},
			reason: "risk paths db/migrations/1.sql; the review did not run 1 of its skills; a check on the head failed; auto_merge is off"},
		{name: "retargeted off main goes back to the builder", item: built(), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), withPR(func(p *PRFacts) { p.BaseRef = "release" })),
			moves: []string{"pr#13:changes-requested"}, effects: []string{"convert_to_draft"}, reason: "is not \"main\""},
		{name: "retargeted off main, no builder", item: pr(13, 12, StateReview), cfg: auto,
			in:    withFacts(verdict(config.StageReview, reviewClean()), withPR(func(p *PRFacts) { p.BaseRef = "release" })),
			moves: []string{"pr#13:needs-human"}, reason: "is not \"main\""},
		// The review ran against a builder's own branch, then the PR went
		// back to main: the review never saw the diff against main.
		{name: "reviewed against another base", item: built(), cfg: auto,
			in:    withFacts(otherBase, withPR(nil)),
			moves: []string{"pr#13:changes-requested"}, effects: []string{"convert_to_draft"}, reason: "review was against base \"builder-stash\""},
		{name: "a held PR still merges on a human's approval", item: pr(13, 12, StateAwaitingMerge), cfg: auto,
			in: withFacts(dash(ActionApproveMerge, func(d *DashboardInput) { d.SHA = head }),
				Facts{PR: func() *PRFacts { p := openPR(); p.ChecksFailed = true; p.LoopStatus = StatusPending; return p }(), ReviewedSHA: head, ReviewedBase: "main"}),
			moves: []string{"pr#13:merging"}, effects: []string{"set_status:success", "enable_auto_merge"}},
	})
}

func TestRatchetItemOpensNoRatchet(t *testing.T) {
	ratchet := issue(12, StateInPR)
	ratchet.RatchetOf = 4
	row{name: "ratchet issue done", item: pr(13, 12, StatePromoting),
		in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
			w.Workflow = "deploy-prod"
			w.Branch = "main"
			w.RunEvent = "push"
			w.SameRepo = true
			w.SHA = merge
			w.Conclusion = "success"
		}), Facts{ActiveCount: 1, PR: mergedPR(), Linked: ratchet}),
		moves: []string{"pr#13:done", "issue#12:done"}}.run(t)
	row{name: "ratchet off", item: pr(13, 12, StatePromoting), cfg: loopCfg(func(c *config.Loop) { c.Ratchet = false }),
		in: withFacts(webhook("workflow_run", "completed", func(w *WebhookInput) {
			w.Workflow = "deploy-prod"
			w.Branch = "main"
			w.RunEvent = "push"
			w.SameRepo = true
			w.SHA = merge
			w.Conclusion = "success"
		}), Facts{ActiveCount: 1, PR: mergedPR(), Linked: issue(12, StateInPR)}),
		moves: []string{"pr#13:done", "issue#12:done"}}.run(t)
	row{name: "OpenRatchetIssue starts intake as chuck", in: dash(ActionStartIntake, func(d *DashboardInput) { d.Number = 30; d.RatchetOf = 12; d.Actor, d.ActorID = "chuck", 0 }),
		moves: []string{"issue#30:intake"}, effects: []string{"launch:intake"}}.run(t)
}

func TestSupersedesTargetsMustExist(t *testing.T) {
	v := &Verdict{Intake: &IntakeVerdict{Outcome: "ready_for_approval", CriteriaIDs: []string{"AC-1"}}}
	runRows(t, []row{
		{name: "missing target", item: issue(12, StateIntake),
			in:    withFacts(verdict(config.StageIntake, v), Facts{IssueCriteria: []string{"AC-1"}, Supersedes: []string{"#4 AC-1", "#4 AC-9"}, SuiteTests: []string{"#4 AC-1"}}),
			moves: []string{"issue#12:needs-human"}, reason: "#4 AC-9"},
		{name: "existing target", item: issue(12, StateIntake),
			in:    withFacts(verdict(config.StageIntake, v), Facts{IssueCriteria: []string{"AC-1"}, Supersedes: []string{"#4 AC-1"}, SuiteTests: []string{"#4 AC-1"}}),
			moves: []string{"issue#12:awaiting-approval"}},
	})
}

func TestAutoAdvanceOffMakesPendingStages(t *testing.T) {
	off := loopCfg(func(c *config.Loop) { c.AutoAdvance = false })
	res := row{name: "review of an old head, manual", item: pr(13, 12, StateReview), cfg: off,
		in:    withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted", ReviewedSHA: newHead}}), Facts{ActiveCount: 1, PR: openPR()}),
		moves: []string{"pr#13:review"}}.run(t)
	if res.Changes[0].PendingStage != config.StageReview {
		t.Errorf("pending stage = %q, want review", res.Changes[0].PendingStage)
	}
	pending := pr(13, 12, StateReview)
	pending.PendingStage = config.StageReview
	runRows(t, []row{
		{name: "run the pending stage", item: pending, cfg: off, in: dash(ActionRunStage, func(d *DashboardInput) { d.Stage = config.StageReview }),
			moves: []string{"pr#13:review"}, effects: []string{"launch:review"}},
		{name: "run a stage that is not pending", item: pending, cfg: off, in: dash(ActionRunStage, func(d *DashboardInput) { d.Stage = config.StageIntake }), reason: "review is pending"},
		{name: "run while a run is open", item: pending, cfg: off, in: withFacts(dash(ActionRunStage, func(d *DashboardInput) { d.Stage = config.StageReview }), Facts{OpenRun: &OpenRun{ID: 3}}), reason: "still open"},
	})
}

func TestStaleAndMismatchedVerdictsDoNothing(t *testing.T) {
	runRows(t, []row{
		{name: "verdict for another stage", item: pr(13, 12, StateValidating),
			in: verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted"}}), reason: "review verdict, but the item is validating"},
		{name: "verdict with no run open", item: pr(13, 12, StateReview),
			in: func() Input {
				in := verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted"}})
				in.Facts.OpenRun = nil
				return in
			}(), reason: "no run is open"},
		{name: "verdict from an older run", item: pr(13, 12, StateReview),
			in: withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "posted"}}), Facts{OpenRun: &OpenRun{ID: 9}}), reason: "run 9 is open"},
	})
}

func TestNeedsHumanRemembersWhereItCameFrom(t *testing.T) {
	res := Transition(pr(13, 12, StateReview), repo, loopCfg(),
		withFacts(verdict(config.StageReview, &Verdict{Review: &ReviewVerdict{Outcome: "failed"}}), Facts{ActiveCount: 1}), now)
	if res.Changes[0].EscalatedFrom != StateReview {
		t.Errorf("escalated_from = %q", res.Changes[0].EscalatedFrom)
	}
	// Closed without merging: the issue re-queues to ready, not in-pr.
	res = Transition(pr(13, 12, StateReview), repo, loopCfg(), withFacts(webhook("pull_request", "closed", nil), Facts{ActiveCount: 1, Linked: issue(12, StateInPR)}), now)
	if res.Changes[1].EscalatedFrom != StateReady {
		t.Errorf("issue escalated_from = %q, want ready", res.Changes[1].EscalatedFrom)
	}
}

// Every state the loop can produce is one the store's CHECK accepts.
// 0007_builders.sql rebuilt items, so its CHECK is the current one.
func TestStatesMatchTheMigration(t *testing.T) {
	sql := readFile(t, "../memory/migrations/0007_builders.sql")
	for _, s := range States {
		if !strings.Contains(sql, "'"+string(s)+"'") {
			t.Errorf("state %s is not in 0007_builders.sql", s)
		}
	}
}

// Transition reads nothing and calls nothing.
func TestPackageImportsNoIO(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		for _, bad := range []string{"net/http", "internal/github", "internal/memory", "database/sql", "os"} {
			if imp == bad || strings.HasSuffix(imp, "/"+bad) {
				t.Errorf("internal/loop imports %s", imp)
			}
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLateMergeWebhookAfterReplayDoesNothing(t *testing.T) {
	for _, s := range []State{StateMerged, StateValidating, StateAwaitingProdApproval, StatePromoting} {
		res := Transition(pr(13, 12, s), repo, loopCfg(),
			webhook("pull_request", "closed", func(w *WebhookInput) { w.Merged = true }), now)
		if len(res.Changes) != 0 || !strings.Contains(res.Reason, "already merged") {
			t.Errorf("%s: changes %v, reason %q; want none, already merged", s, moves(res), res.Reason)
		}
	}
}

func TestTooManyFilesIsARiskPath(t *testing.T) {
	p := openPR()
	p.ChangedFiles, p.TooManyFiles = nil, true
	res := Transition(pr(13, 12, StateReview), repo, loopCfg(),
		withFacts(verdict(config.StageReview, reviewClean()), Facts{ActiveCount: 1, PR: p}), now)
	if got := moves(res); !slices.Equal(got, []string{"pr#13:awaiting-merge"}) {
		t.Fatalf("moves %v; want awaiting-merge", got)
	}
	if got := kinds(res); !slices.Equal(got, []string{"set_status:pending"}) {
		t.Errorf("effects %v; want a pending hold", got)
	}
	if !strings.Contains(res.Reason, "3000") {
		t.Errorf("reason %q; want it to name the file limit", res.Reason)
	}
}

func TestEscalate(t *testing.T) {
	res := Escalate(*pr(13, 12, StateMerging), loopCfg(), "merge failed three ticks running")
	if got := moves(res); !slices.Equal(got, []string{"pr#13:needs-human"}) {
		t.Fatalf("moves %v", got)
	}
	if res.Changes[0].EscalatedFrom != StateMerging {
		t.Errorf("escalated_from %q; want merging", res.Changes[0].EscalatedFrom)
	}
	var mention bool
	for _, e := range res.Effects {
		mention = mention || e.Kind == EffectMention
	}
	if !mention {
		t.Error("no mention for the escalation")
	}
	for _, s := range []State{StateNeedsHuman, StateDone, StateClosed} {
		if res := Escalate(*pr(13, 12, s), loopCfg(), "x"); len(res.Changes) != 0 {
			t.Errorf("%s escalated: %v", s, moves(res))
		}
	}
}

// Issue #73: chuck assigns a builder instead of launching a build, and a
// repo that names none holds approved work in unstaffed.
func TestBuilderAssignment(t *testing.T) {
	none := loopCfg(func(c *config.Loop) { c.Builders = nil })
	two := loopCfg(func(c *config.Loop) { c.Builders = []string{"tinker", "forge"}; c.WIPLimit = 3 })
	tick := Input{Kind: InputTick}
	runRows(t, []row{
		{name: "approve with no builder named", item: issue(12, StateAwaitingApproval), cfg: none, in: dash(ActionApprove, nil),
			moves: []string{"issue#12:unstaffed"}, reason: "names no builder"},
		{name: "unstaffed needs no WIP slot", item: issue(12, StateReady), cfg: none,
			in:    withFacts(tick, Facts{ActiveCount: 1, Ready: []Item{*issue(12, StateReady)}}),
			moves: []string{"issue#12:unstaffed"}},
		{name: "unstaffed waits while none is named", item: issue(12, StateUnstaffed), cfg: none, in: tick, reason: "waiting for a builder"},
		{name: "unstaffed comes back once one is named", item: issue(12, StateUnstaffed), in: tick,
			moves: []string{"issue#12:building"}, effects: []string{"builder_label"}},
		{name: "unstaffed comes back but WIP is full", item: issue(12, StateUnstaffed), in: withFacts(tick, Facts{ActiveCount: 1}),
			moves: []string{"issue#12:ready"}},
		{name: "unchecked permissions escalate", item: issue(12, StateReady),
			in:    withFacts(tick, Facts{BuilderPermissions: map[string]string{}}),
			moves: []string{"issue#12:needs-human"}, reason: "has not read its App's permissions"},
		{name: "a refused builder escalates", item: issue(12, StateReady),
			in:    withFacts(tick, Facts{BuilderPermissions: map[string]string{"tinker": "it holds statuses: write"}}),
			moves: []string{"issue#12:needs-human"}, reason: "holds statuses: write"},
		{name: "a refused builder is passed over for one that passed", item: issue(12, StateReady), cfg: two,
			in:    withFacts(tick, Facts{BuilderActive: map[string]int{"forge": 2}, BuilderPermissions: map[string]string{"tinker": "it holds statuses: write", "forge": ""}}),
			moves: []string{"issue#12:building"}, effects: []string{"builder_label"}, reason: "assigned builder forge"},
		{name: "an unchecked builder is passed over for one that passed", item: issue(12, StateReady), cfg: two,
			in:    withFacts(tick, Facts{BuilderPermissions: map[string]string{"forge": ""}}),
			moves: []string{"issue#12:building"}, effects: []string{"builder_label"}, reason: "assigned builder forge"},
		{name: "escalates with every builder's reason when none passes", item: issue(12, StateReady), cfg: two,
			in:    withFacts(tick, Facts{BuilderPermissions: map[string]string{"forge": "its App holds workflows: write"}}),
			moves: []string{"issue#12:needs-human"}, reason: "builder tinker not assigned: chuck has not read its App's permissions; builder forge not assigned: its App holds workflows: write"},
		{name: "re-queue to building launches nothing", item: func() *Item {
			i := issue(12, StateNeedsHuman)
			i.EscalatedFrom = StateBuilding
			i.Builder = "tinker"
			return i
		}(),
			in: dash(ActionRequeue, nil), moves: []string{"issue#12:building"}},
	})

	// Fewest active first, ties to the first listed, counting this
	// result's own assignments.
	res := row{name: "spread over two builders", item: issue(12, StateReady), cfg: two,
		in: withFacts(tick, Facts{BuilderActive: map[string]int{"tinker": 1},
			Ready: []Item{*issue(12, StateReady), *issue(14, StateReady), *issue(16, StateReady)}}),
		moves:   []string{"issue#12:building", "issue#14:building", "issue#16:building"},
		effects: []string{"builder_label", "builder_label", "builder_label"}}.run(t)
	var got []string
	for _, c := range res.Changes {
		got = append(got, c.Builder)
	}
	if want := []string{"forge", "tinker", "forge"}; !slices.Equal(got, want) {
		t.Errorf("builders %v; want %v", got, want)
	}
	for i, e := range res.Effects {
		if e.Kind == EffectBuilderLabel && e.Text == "" {
			t.Errorf("effect %d labels no builder", i)
		}
	}
}

// An escalation at assignment keeps the approval: re-queue goes to ready,
// not back to awaiting-approval.
func TestRefusedAssignmentKeepsTheApproval(t *testing.T) {
	res := row{name: "approve with an unchecked builder", item: issue(12, StateAwaitingApproval),
		in:    withFacts(dash(ActionApprove, nil), Facts{BuilderPermissions: map[string]string{}}),
		moves: []string{"issue#12:needs-human"}}.run(t)
	if got := res.Changes[0].EscalatedFrom; got != StateReady {
		t.Fatalf("escalated_from %q; want ready", got)
	}
	i := issue(12, StateNeedsHuman)
	i.EscalatedFrom = res.Changes[0].EscalatedFrom
	row{name: "re-queue after the refusal", item: i, in: withFacts(dash(ActionRequeue, nil), Facts{BuilderPermissions: map[string]string{}}),
		moves: []string{"issue#12:needs-human"}, reason: "has not read"}.run(t)
}

// mergeOnlyCfg is a repo whose loop.json leaves out deploy and validate (#89).
func mergeOnlyCfg(t *testing.T) *config.Loop {
	t.Helper()
	c, err := config.ParseLoop([]byte(`{
		"default_branch": "main", "wip_limit": 1, "merge_method": "SQUASH", "builders": ["tinker"],
		"limits": {"review_rounds": 3, "stale_hours": 6},
		"models": {"default": "claude-sonnet-5-5"}, "max_turns": {"default": 10},
		"machines": {"default": "shared-cpu-1x:1024"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ptr(s string) *string { return &s }
