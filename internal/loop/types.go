package loop

import (
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
)

// State is where an item is in the loop. The values are the CHECK list on
// items.state in migrations 0004 and 0007.
type State string

const (
	StateIntake               State = "intake"
	StateAwaitingApproval     State = "awaiting-approval"
	StateNeedsHuman           State = "needs-human"
	StateReady                State = "ready"
	StateUnstaffed            State = "unstaffed" // approved, but the repo names no builder
	StateBuilding             State = "building"
	StateInPR                 State = "in-pr"
	StateReview               State = "review"
	StateChangesRequested     State = "changes-requested" // a review found something; waiting for the builder
	StateAwaitingMerge        State = "awaiting-merge"
	StateMerging              State = "merging"
	StateMerged               State = "merged"
	StateValidating           State = "validating"
	StateAwaitingProdApproval State = "awaiting-prod-approval"
	StatePromoting            State = "promoting"
	StateDone                 State = "done"
	StateClosed               State = "closed"
)

// States lists every state.
var States = []State{
	StateIntake, StateAwaitingApproval, StateNeedsHuman, StateReady, StateUnstaffed, StateBuilding, StateInPR,
	StateReview, StateChangesRequested, StateAwaitingMerge, StateMerging, StateMerged, StateValidating,
	StateAwaitingProdApproval, StatePromoting, StateDone, StateClosed,
}

// Active reports whether a state is work in progress: it holds a WIP slot
// or is on dev. An active item can go stale.
func (s State) Active() bool { return s.HoldsSlot() || s.OnDev() }

// HoldsSlot reports whether a state counts against wip_limit: the work
// before the merge. Checking a merged PR (#193) takes no slot, so chuck
// builds and reviews other work while it runs.
func (s State) HoldsSlot() bool {
	switch s {
	case StateBuilding, StateReview, StateChangesRequested, StateMerging:
		return true
	}
	return false
}

// OnDev reports whether a state is a merged PR being deployed to dev,
// checked there or promoted. Merges take turns on dev (#193): one waits
// in merging while another PR is in one of these states.
func (s State) OnDev() bool {
	switch s {
	case StateMerged, StateValidating, StatePromoting:
		return true
	}
	return false
}

// Terminal reports whether nothing moves an item out of s.
func (s State) Terminal() bool { return s == StateDone || s == StateClosed }

// stageFor is the stage a state runs a worker for, if any.
func stageFor(s State) (config.Stage, bool) {
	switch s {
	case StateIntake:
		return config.StageIntake, true
	case StateReview:
		return config.StageReview, true
	case StateValidating:
		return config.StageValidate, true
	}
	return "", false
}

// Item kinds.
const (
	KindIssue = "issue"
	KindPR    = "pr"
)

// Item is the loop's view of an issue or PR.
type Item struct {
	ID            int64 // 0 for an item a Change creates
	Kind          string
	Number        int
	IssueNumber   int // for a PR: the issue it serves
	RatchetOf     int // for a ratchet issue: the issue it covers
	State         State
	StateSince    time.Time
	EscalatedFrom State
	PendingStage  config.Stage
	Builder       string    // the builder chuck assigned; "" if none
	NudgedAt      time.Time // when chuck nudged the builder in this state; zero if not
	ApprovedBody  string    // the body a person approved, which says what it waits for (#176)
}

// Key names an item whether or not it has been stored yet.
type Key struct {
	Kind   string
	Number int
}

func (it Item) Key() Key { return Key{it.Kind, it.Number} }

// OwnPlan says that Issue is part of Plan, at any depth.
type OwnPlan struct{ Issue, Plan int }

// Repo is what Transition needs to know about the repo and who to trust.
type Repo struct {
	FullName string
	Humans   []int64 // config/chuck.yaml humans
	// Builders are config/chuck.yaml's builder Apps. A handoff is trusted
	// by their bot ids and branch prefixes.
	Builders []config.Builder
}

// builderFor is the builder whose bot user is id and, when that bot
// carries several builders (one App shared by many, told apart by branch
// prefix), whose branch_prefix holds ref, the PR's head branch. With one
// builder on the bot it is that builder whatever ref is, so the handoff's
// own branch check names a wrong branch.
func (r Repo) builderFor(id int64, ref string) (config.Builder, bool) {
	var on []config.Builder
	for _, b := range r.Builders {
		if id > 0 && b.BotID == id {
			on = append(on, b)
		}
	}
	if len(on) == 1 {
		return on[0], true
	}
	for _, b := range on {
		if b.BranchPrefix != "" && strings.HasPrefix(ref, b.BranchPrefix) && ref != b.BranchPrefix {
			return b, true
		}
	}
	return config.Builder{}, false
}

// isBuilderNamed reports whether id is the bot user of the builder named
// name: the one chuck's own record assigned.
func (r Repo) isBuilderNamed(id int64, name string) bool {
	for _, b := range r.Builders {
		if id > 0 && name != "" && b.BotID == id && b.Name == name {
			return true
		}
	}
	return false
}

func (r Repo) isHuman(id int64) bool {
	for _, h := range r.Humans {
		if h == id && id > 0 {
			return true
		}
	}
	return false
}

// InputKind says what happened.
type InputKind string

const (
	InputWebhook   InputKind = "webhook"
	InputVerdict   InputKind = "verdict"
	InputDashboard InputKind = "dashboard"
	InputTick      InputKind = "tick"
)

// Input is one event for one item.
type Input struct {
	Kind    InputKind
	Webhook *WebhookInput
	Verdict *VerdictInput
	Action  *DashboardInput
	Facts   Facts
}

// WebhookInput is the part of a GitHub delivery the table reads. The
// caller maps the payload; Transition trusts only SenderID for identity.
type WebhookInput struct {
	Event       string // issues, pull_request, pull_request_review, workflow_run
	Action      string // labeled, synchronize, closed, submitted, completed
	Label       string
	SenderID    int64
	Number      int    // issue or PR number
	SHA         string // PR head (pull_request), commit_id (review), head_sha (workflow_run)
	BaseRef     string // base branch in the signed handoff
	BaseChanged bool   // pull_request.edited with changes.base
	Body        string // issues: the issue body in the signed delivery
	Merged      bool   // pull_request.closed
	Draft       bool   // pull_request.opened: the PR was opened as a draft
	// pull_request_review.
	ReviewState string // approved, changes_requested, commented
	// workflow_run.
	Workflow   string // the workflow file name or name, matched against loop.json deploy
	Branch     string
	Conclusion string // success, failure, cancelled, ...
	// RunEvent is what triggered the run (push, workflow_dispatch, or
	// pull_request for a fork's run), and SameRepo that the run's head
	// repository is this repository. A fork can name its branch main and
	// reuse a workflow name, so the branch alone proves nothing.
	RunEvent string
	SameRepo bool
	// RunCreated is when GitHub created the run. A dispatched run created
	// before the item reached its state was not dispatched for it.
	RunCreated time.Time
}

// VerdictInput is a worker's report, or chuck's own error for a run that
// produced none.
type VerdictInput struct {
	RunID   int64
	Stage   config.Stage
	Attempt int
	Verdict *Verdict // nil when Err is set
	Err     string   // timeout, machine gone, cancelled, invalid verdict
	// SameAttempt means the run failed without using its attempt (the
	// Machine never started, or the API key ran out of credit): relaunch
	// the stage as the same attempt, whatever the caps say.
	SameAttempt bool
	// Escalate sends the item to needs-human whatever attempts remain: the
	// run's report could not be trusted (it failed its schema), so another
	// attempt would only repeat it unseen.
	Escalate bool
}

// DashboardAction is a button on the dashboard.
type DashboardAction string

const (
	ActionStartIntake DashboardAction = "start_intake"
	ActionApprove     DashboardAction = "approve"
	ActionUnapprove   DashboardAction = "unapprove"
	// ActionRelease takes an issue back from its builder before it hands
	// off a PR (#184).
	ActionRelease DashboardAction = "release"
	// ActionCloseApproach closes a parent that is only an approach (#113):
	// it never approves anything for building.
	ActionCloseApproach DashboardAction = "close_approach"
	// ActionReintake sends an issue waiting for approval back to intake
	// after a person answered chuck on it from the dashboard (#134): the
	// answer is already on the issue, in that person's own edit, so intake
	// reads it and rewrites the criteria. It approves nothing.
	ActionReintake DashboardAction = "reintake"
	// ActionSendBack sends a PR held for a person back to its builder
	// with that person's feedback (#154): the feedback is already on the
	// PR as their own comment, so the builder reads it and fixes the PR.
	// It approves and merges nothing.
	ActionSendBack     DashboardAction = "send_back"
	ActionRunStage     DashboardAction = "run_stage"
	ActionApproveMerge DashboardAction = "approve_merge"
	ActionPromote      DashboardAction = "promote"
	ActionRequeue      DashboardAction = "requeue"
	ActionCloseOut     DashboardAction = "close_out"
	ActionCancelRun    DashboardAction = "cancel_run"
)

// DashboardInput is a button press by a logged-in human, or by chuck itself
// for OpenRatchetIssue.
type DashboardInput struct {
	Action  DashboardAction
	Actor   string // GitHub login, or "chuck"
	ActorID int64  // 0 for chuck
	Number  int    // StartIntake: the issue
	// RatchetOf marks a StartIntake that the OpenRatchetIssue effect made.
	RatchetOf int
	Stage     config.Stage // RunStage
	SHA       string       // ApproveMerge: the head the human saw
	// CancelRun: the run the human saw. Zero cancels whichever run is
	// open; otherwise a press for a run that has since ended is refused,
	// so a stale page cannot cancel the run that replaced it.
	RunID int64
}

// DoctorResult is what doctor (internal/doctor) said of a repo: the checks
// that missed, by name. Rows to review, and rows chuck's App cannot read,
// are not in it, since they hold no work.
type DoctorResult struct{ Misses []string }

// Facts are what the caller read from GitHub and the store for this input.
type Facts struct {
	// WIP. ActiveCount counts the items holding a WIP slot, the item
	// itself included. Ready is every ready item in the repo, oldest first.
	ActiveCount int
	Ready       []Item
	// OnDev lists the other PRs of the repo that hold dev (#193): on dev
	// (State.OnDev), or approved in merging. By number, lowest first. A PR
	// waits in merging while it has any.
	OnDev []int
	// WaitApproved is set for a PR waiting in merging for its turn on dev
	// that a human approved (it came from awaiting-merge). A wait that
	// came from a clean review has its fact holds checked again before
	// the tick approves it.
	WaitApproved bool
	// Attempts used per stage for this item, counting DISTINCT attempt.
	Attempts map[config.Stage]int
	// Builders. BuilderActive counts the repo's items holding a WIP slot
	// per assigned builder. BuilderPermissions holds the permission check from the
	// spec's "Builders" for each builder chuck checked: "" passed, anything
	// else is why it was refused (a held permission, or a failed read). A
	// builder with no entry has not been checked, and chuck assigns only a
	// builder whose permissions it has seen.
	BuilderActive      map[string]int
	BuilderPermissions map[string]string
	// Doctor is what doctor said of the repo (#168); nil means it did not
	// run for this input. chuck assigns nothing without one that has no miss.
	Doctor *DoctorResult
	// DependsClosed are the issues, of those the ready ones depend on, that
	// GitHub says are closed (#176), and plans whose every part is. One not
	// here is open or was not read, and holds the issue that names it.
	DependsClosed []int
	// OwnPlans are the plans among them that the issue which names them is
	// itself part of. A plan ends after its last part, so none waits for it.
	OwnPlans []OwnPlan
	// The linked item: the issue a PR serves, or the PR an in-pr issue
	// follows.
	Linked *Item
	// Intake.
	IssueCriteria []string // AC-n ids in the issue body
	// ApprovalBody is the issue body an approval is for; nil otherwise.
	ApprovalBody   *string
	Supersedes     []string // "#N AC-n" targets of Supersedes lines in the issue body
	SuiteTests     []string // "#N AC-n" provenance of every test in the suite
	SubIssuesKnown []int    // sub-issues already in the loop
	SubIssues      []int    // the issue's sub-issues as GitHub lists them (intake, and an approval)
	// Claims are the loop issues that a PR not yet in the loop closes
	// ("Closes #n"), for a handoff. Linked is that issue when there is
	// exactly one.
	Claims []int
	// SelfStartIssue is the one open issue a self_start builder's PR closes
	// that has no item in the loop (#89), or 0. The engine reads it only
	// when the PR claims no loop issue and closes exactly one issue.
	SelfStartIssue int
	PR             *PRFacts
	// The revision accepted for this review, including a pending launch.
	ReviewHead, ReviewBase string
	// A head change without a matching push delivery caused this
	// escalation. A signed delivery for the live head can resolve it.
	UnattributedHead string
	DeferredPusher   int64 // verified push on that head waiting for WIP
	// The head the last review verdict reported.
	ReviewedSHA string
	// The PR's base branch when that review launched (runs.base_ref),
	// empty for a review recorded before chuck wrote it.
	ReviewedBase string
	// For a review verdict: its comment is chuck's App's, unedited since
	// the worker posted it, and says "No issues found at" the reviewed sha.
	// Without it a clean verdict is held for a human. With it, a verdict
	// that still counts findings is held too, not sent to the builder,
	// since the comment gives the builder nothing to fix.
	ReviewSaysClean bool
	// The run still open on this item, if any. For a verdict input it is
	// the run the verdict is for: the caller ends that run in the same
	// commit as the result, so a verdict whose run has already ended (a
	// duplicate post, a late one) finds no open run and does nothing.
	OpenRun *OpenRun
}

// PRFacts is the PR as GitHub has it now.
type PRFacts struct {
	Number  int
	Open    bool
	Merged  bool
	HeadSHA string
	HeadRef string
	BaseRef string
	Draft   bool
	// SameRepo is the PR's head branch living in this repository, not in
	// a fork. A deleted head repository counts as a fork.
	SameRepo      bool
	MergeSHA      string
	AuthorID      int64
	ClosesIssue   bool // the body or a closing keyword references the issue
	ChecksFailed  bool
	ChangedFiles  []string
	PreviousNames []string // renamed files' old paths: a rename out of a risk path is a risk-path change
	// TooManyFiles means GitHub would not list every changed file (it
	// stops at 3000). The list is then partial, so the PR is treated as
	// touching a risk path: a human approves it.
	TooManyFiles bool
	// LoopStatus is the chuck/loop status on the head: "" when there is
	// none. Only chuck sets it, so at awaiting-merge "pending" means a
	// clean review is held for a human's approval (risk paths, auto_merge
	// off, or another hold). A failure blocks approval: legacy sweep
	// findings require review; withdrawal must first return to pending.
	LoopStatus string
	// Conflict is GitHub reporting that the PR conflicts with its base
	// (mergeable false, mergeable_state dirty, github.PR.Conflicted).
	// Unknown is false: GitHub may not have worked it out yet.
	Conflict bool
}

// OpenRun is a run that has not ended.
type OpenRun struct {
	ID      int64
	Stage   config.Stage
	Attempt int
	// BaseRef is the PR's base when the run launched (runs.base_ref):
	// for a review, the base it reviewed against.
	BaseRef string
}

// Change moves one item. Item.ID zero creates it.
type Change struct {
	Item          Item // the item before the change; for a create, Kind, Number, IssueNumber, RatchetOf
	To            State
	EscalatedFrom State
	PendingStage  config.Stage
	Reason        string
	// Builder is set when the change assigns a builder; "" leaves
	// items.builder as it is.
	Builder string
	// Nudge sets items.nudged_at to the change's time. Only a change
	// that keeps the item's state sets it; any change of state clears it.
	Nudge bool
	// Criteria is set by an approval: the issue body it approved, which
	// sets items.criteria. Nil leaves it as it is.
	Criteria *string
}

// EffectKind is what the executor does.
type EffectKind string

const (
	EffectStateLabel       EffectKind = "state_label" // mirror the state as a loop:* label
	EffectMention          EffectKind = "mention"     // comment that mentions the humans
	EffectLaunch           EffectKind = "launch"
	EffectSetStatus        EffectKind = "set_status" // chuck/loop on SHA
	EffectEnableAutoMerge  EffectKind = "enable_auto_merge"
	EffectDisableAutoMerge EffectKind = "disable_auto_merge"
	EffectWithdrawApproval EffectKind = "withdraw_approval" // executor binds SHA from the transition into merging
	EffectDispatchWorkflow EffectKind = "dispatch_workflow"
	EffectDestroyMachine   EffectKind = "destroy_machine"
	EffectOpenRatchetIssue EffectKind = "open_ratchet_issue"
	EffectBuilderLabel     EffectKind = "builder_label"    // add builder:<Text> to the issue
	EffectBuilderUnlabel   EffectKind = "builder_unlabel"  // take builder:<Text> off the issue
	EffectConvertToDraft   EffectKind = "convert_to_draft" // so the builder's next ready for review is a fresh signal
	EffectNudge            EffectKind = "nudge"            // comment naming the builder:<Text> label
	// EffectConflict tells builder:<Text> its PR conflicts with its base
	// (BaseRef) at SHA and must merge the base in (#172). State is the
	// state the PR left, so the comment says an approval was withdrawn
	// only when it left merging.
	EffectConflict EffectKind = "conflict_comment"
)

// Status values for chuck/loop.
const (
	StatusPending = "pending"
	StatusSuccess = "success"
	StatusFailure = "failure"
)

// Effect is one thing the executor does after committing the changes.
type Effect struct {
	Kind           EffectKind   `json:"kind"`
	Item           Key          `json:"item"`
	State          State        `json:"state,omitempty"`
	Stage          config.Stage `json:"stage,omitempty"`
	SHA            string       `json:"sha,omitempty"`
	DeferredPusher int64        `json:"deferred_pusher,omitempty"`
	BaseRef        string       `json:"base_ref,omitempty"` // reviewed base for green status and merge retries
	Status         string       `json:"status,omitempty"`
	Text           string       `json:"text,omitempty"`
	Workflow       string       `json:"workflow,omitempty"`
	RunID          int64        `json:"run_id,omitempty"`
}

// Result is what Transition decided. With no Changes, nothing moves and
// Reason says why, for the webhook row.
type Result struct {
	Changes []Change
	Effects []Effect
	Reason  string
}
