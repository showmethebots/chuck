//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/showmethebots/chuck/internal/doctor/doctortest"
	"github.com/showmethebots/chuck/internal/engine"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/memory"
)

// The fake GitHub is the engine's own test fake (internal/engine/fake_test.go),
// copied because a _test.go file cannot be imported. It is one repository
// and one App in memory.

const (
	human    = int64(40615752)
	bot      = int64(9000)
	instID   = int64(7)
	repoGHID = int64(500)
)

type fakeIssue struct {
	title    string
	body     string
	labels   []string
	comments []github.IssueComment
	events   []github.IssueEvent
	subs     []int
}

// fakeGitHub is one repository and one App, in memory. As in the engine's
// fake, fail holds an error a method returns and calls counts every
// method; this test sets no failure and reads no count, so the helpers
// that do are left out (golangci-lint, run with the e2e tag, flags them).
type fakeGitHub struct {
	mu       sync.Mutex
	loopJSON string // "" means no loop.json
	loopSHA  string
	issues   map[int]*fakeIssue
	prs      map[int]*github.PR
	files    map[int][]github.File
	reviews  map[int][]github.Review
	runs     map[string][]github.CheckRun
	statuses map[string][]github.Status
	wfRuns   map[string][]github.WorkflowRun
	// dispatchRuns are listed by workflow file, not head sha.
	dispatchRuns []github.WorkflowRun
	// clock dates the events labelBy records.
	clock     func() time.Time
	fail      map[string]error
	calls     map[string]int
	setStatus []string // "sha state"
	merged    []string
	dispatch  []string
	nextID    int64
	// users and apps answer UserByID and AppBySlug; an unknown slug is
	// GitHub's 404, as for a private App.
	users map[int64]github.User
	apps  map[string]github.AppInfo
	// doctor answers Get, doctor's reads (#168).
	doctor *doctortest.Repo
}

func newFakeGitHub() *fakeGitHub {
	d := doctortest.Passing("showmethebots/demos", "tinker/")
	d.App(41, tinkerBot, "tinker-minion")
	return &fakeGitHub{
		doctor:   d,
		loopJSON: validLoop, loopSHA: "blob1",
		issues: map[int]*fakeIssue{}, prs: map[int]*github.PR{}, files: map[int][]github.File{},
		reviews: map[int][]github.Review{}, runs: map[string][]github.CheckRun{},
		statuses: map[string][]github.Status{}, wfRuns: map[string][]github.WorkflowRun{},
		fail: map[string]error{}, calls: map[string]int{},
		users: map[int64]github.User{}, apps: map[string]github.AppInfo{},
	}
}

func (f *fakeGitHub) enter(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[name]++
	return f.fail[name]
}

func (f *fakeGitHub) issue(n int) *fakeIssue {
	if f.issues[n] == nil {
		f.issues[n] = &fakeIssue{}
	}
	return f.issues[n]
}

// labelBy adds a label as a person would, with the event GitHub records.
func (f *fakeGitHub) labelBy(n int, label string, actor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issue(n)
	is.labels = append(is.labels, label)
	f.nextID++
	ev := github.IssueEvent{ID: f.nextID, Event: "labeled", Actor: github.User{ID: actor}, CreatedAt: f.clock()}
	ev.Label.Name = label
	is.events = append(is.events, ev)
}

// Source.

func (f *fakeGitHub) Apps() []string { return []string{"showmethebots"} }
func (f *fakeGitHub) Installations(context.Context, string) ([]engine.Installation, error) {
	if err := f.enter("Installations"); err != nil {
		return nil, err
	}
	r := github.Repository{ID: repoGHID, Name: "demos", FullName: "showmethebots/demos", DefaultBranch: "main"}
	r.Owner.Login = "showmethebots"
	return []engine.Installation{{ID: instID, Repos: []github.Repository{r}}}, nil
}
func (f *fakeGitHub) Repo(memory.Repo) (engine.RepoAPI, error)     { return f, nil }
func (f *fakeGitHub) BotID(context.Context, string) (int64, error) { return bot, nil }

// RepoAPI reads.

func (f *fakeGitHub) GetIssue(_ context.Context, n int) (github.Issue, error) {
	if err := f.enter("GetIssue"); err != nil {
		return github.Issue{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issue(n)
	out := github.Issue{Number: n, Body: is.body, State: "open"}
	for _, l := range is.labels {
		out.Labels = append(out.Labels, struct {
			Name string `json:"name"`
		}{l})
	}
	return out, nil
}

func (f *fakeGitHub) IssueComments(_ context.Context, n int) ([]github.IssueComment, error) {
	if err := f.enter("IssueComments"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]github.IssueComment(nil), f.issue(n).comments...), nil
}

func (f *fakeGitHub) IssueBodyEditedAt(context.Context, int) (time.Time, error) {
	return time.Time{}, f.enter("IssueBodyEditedAt")
}

func (f *fakeGitHub) IssueEvents(_ context.Context, n int) ([]github.IssueEvent, error) {
	if err := f.enter("IssueEvents"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]github.IssueEvent(nil), f.issue(n).events...), nil
}

func (f *fakeGitHub) SubIssues(_ context.Context, n int) ([]github.Issue, error) {
	if err := f.enter("SubIssues"); err != nil {
		return nil, err
	}
	var out []github.Issue
	for _, s := range f.issue(n).subs {
		out = append(out, github.Issue{Number: s, State: "open"})
	}
	return out, nil
}

func (f *fakeGitHub) OpenIssuesWithLabel(_ context.Context, label string) ([]github.Issue, error) {
	if err := f.enter("OpenIssuesWithLabel"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []github.Issue
	for n, is := range f.issues {
		for _, l := range is.labels {
			if l == label {
				g := github.Issue{Number: n, Title: is.title, Body: is.body, State: "open"}
				if f.prs[n] != nil {
					g.PullRequest = &struct{}{}
				}
				out = append(out, g)
			}
		}
	}
	return out, nil
}

func (f *fakeGitHub) PullRequest(_ context.Context, n int) (github.PR, error) {
	if err := f.enter("PullRequest"); err != nil {
		return github.PR{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[n]
	if !ok {
		return github.PR{}, &github.APIError{Status: 404, Message: "Not Found"}
	}
	return *pr, nil
}

func (f *fakeGitHub) PRFiles(_ context.Context, n int) ([]github.File, error) {
	if err := f.enter("PRFiles"); err != nil {
		return nil, err
	}
	return f.files[n], nil
}

func (f *fakeGitHub) Reviews(_ context.Context, n int) ([]github.Review, error) {
	if err := f.enter("Reviews"); err != nil {
		return nil, err
	}
	return f.reviews[n], nil
}

func (f *fakeGitHub) ReviewComments(_ context.Context, n int) ([]github.ReviewComment, error) {
	if err := f.enter("ReviewComments"); err != nil {
		return nil, err
	}
	return nil, nil
}

func (f *fakeGitHub) CheckRuns(_ context.Context, sha string) ([]github.CheckRun, error) {
	if err := f.enter("CheckRuns"); err != nil {
		return nil, err
	}
	return f.runs[sha], nil
}

func (f *fakeGitHub) Statuses(_ context.Context, sha string) ([]github.Status, error) {
	if err := f.enter("Statuses"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]github.Status(nil), f.statuses[sha]...), nil
}

func (f *fakeGitHub) WorkflowRuns(_ context.Context, sha string) ([]github.WorkflowRun, error) {
	if err := f.enter("WorkflowRuns"); err != nil {
		return nil, err
	}
	return f.wfRuns[sha], nil
}

func (f *fakeGitHub) DispatchRuns(_ context.Context, wf string, since time.Time) ([]github.WorkflowRun, error) {
	if err := f.enter("DispatchRuns"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []github.WorkflowRun
	for _, r := range f.dispatchRuns {
		if r.Event == "workflow_dispatch" && strings.HasSuffix(r.Path, "/"+wf) && !r.CreatedAt.Before(since) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeGitHub) ReadFile(_ context.Context, path, ref string) (github.Blob, error) {
	if err := f.enter("ReadFile"); err != nil {
		return github.Blob{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if path != github.LoopConfigPath || ref != "main" {
		return github.Blob{}, fmt.Errorf("read %s at %s", path, ref)
	}
	if f.loopJSON == "" {
		return github.Blob{}, github.ErrNotFound
	}
	return github.Blob{SHA: f.loopSHA, Content: []byte(f.loopJSON)}, nil
}

// ReadSmallFile reads as ReadFile does: the e2e fake holds no charter, so
// the powers check reads nothing more.
func (f *fakeGitHub) ReadSmallFile(ctx context.Context, path, ref string) (github.Blob, error) {
	return f.ReadFile(ctx, path, ref)
}

func (f *fakeGitHub) MergeBase(_ context.Context, base, _ string) (string, error) {
	if err := f.enter("MergeBase"); err != nil {
		return "", err
	}
	return base, nil
}

func (f *fakeGitHub) Get(_ context.Context, path string) ([]byte, error) {
	if err := f.enter("Get"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.doctor.File(github.LoopConfigPath, f.loopJSON)
	if b, ok := f.doctor.Answers[path]; ok {
		return []byte(b), nil
	}
	if path == f.doctor.Path("/actions/secrets") || path == f.doctor.Path("/actions/permissions/workflow") {
		return nil, &github.APIError{Status: 403, Method: "GET", Path: path, Message: "Resource not accessible by integration"}
	}
	return nil, &github.APIError{Status: 404, Method: "GET", Path: path, Message: "Not Found"}
}

func (f *fakeGitHub) UserByID(_ context.Context, id int64) (github.User, error) {
	if err := f.enter("UserByID"); err != nil {
		return github.User{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.users[id]; ok {
		return u, nil
	}
	return github.User{ID: id, Login: "cwinters8"}, nil
}

func (f *fakeGitHub) AppBySlug(_ context.Context, slug string) (github.AppInfo, error) {
	if err := f.enter("AppBySlug"); err != nil {
		return github.AppInfo{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.apps[slug]
	if !ok {
		return github.AppInfo{}, &github.APIError{Status: 404, Method: "GET", Path: "/apps/" + slug, Message: "Not Found"}
	}
	return a, nil
}

// RepoAPI writes.

func (f *fakeGitHub) AddLabel(_ context.Context, n int, label string) error {
	if err := f.enter("AddLabel"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issue(n)
	is.labels = append(is.labels, label)
	return nil
}

func (f *fakeGitHub) CreateIssue(_ context.Context, title, body string, labels []string) (github.Issue, error) {
	if err := f.enter("CreateIssue"); err != nil {
		return github.Issue{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 100
	for f.issues[n] != nil || f.prs[n] != nil {
		n++
	}
	f.issues[n] = &fakeIssue{title: title, body: body, labels: append([]string(nil), labels...)}
	return github.Issue{Number: n, Title: title, Body: body, State: "open"}, nil
}

func (f *fakeGitHub) RemoveLabel(_ context.Context, n int, label string) error {
	if err := f.enter("RemoveLabel"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issue(n)
	var keep []string
	for _, l := range is.labels {
		if l != label {
			keep = append(keep, l)
		}
	}
	is.labels = keep
	return nil
}

func (f *fakeGitHub) Comment(_ context.Context, n int, body, marker string) (string, error) {
	if err := f.enter("Comment"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	is := f.issue(n)
	is.comments = append(is.comments, github.IssueComment{ID: f.nextID, Body: body + "\n\n" + github.MarkerText(marker),
		User: github.User{ID: bot}})
	return "", nil
}

func (f *fakeGitHub) SetStatus(_ context.Context, sha, state, _, _ string) error {
	if err := f.enter("SetStatus"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setStatus = append(f.setStatus, sha+" "+state)
	f.statuses[sha] = append([]github.Status{{State: state, Context: github.StatusContext, Creator: github.User{ID: bot}}}, f.statuses[sha]...)
	return nil
}

func (f *fakeGitHub) DispatchWorkflow(_ context.Context, wf, ref string, in map[string]string) error {
	if err := f.enter("DispatchWorkflow"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dispatch = append(f.dispatch, wf+"@"+ref+" "+in["sha"])
	return nil
}

func (f *fakeGitHub) AutoMerge(_ context.Context, pr github.PR, sha, method string) (bool, error) {
	if err := f.enter("AutoMerge"); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merged = append(f.merged, fmt.Sprintf("#%d %s %s", pr.Number, sha, method))
	f.prs[pr.Number].AutoMerge = &struct{}{}
	return false, nil
}

func (f *fakeGitHub) DisableAutoMerge(_ context.Context, nodeID string) error {
	if err := f.enter("DisableAutoMerge"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.prs {
		if pr.NodeID == nodeID {
			pr.AutoMerge = nil
			return nil
		}
	}
	return fmt.Errorf("no PR with node id %q", nodeID)
}

func (f *fakeGitHub) ConvertToDraft(_ context.Context, nodeID string) error {
	if err := f.enter("ConvertToDraft"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.prs {
		if pr.NodeID == nodeID {
			pr.Draft = true
			return nil
		}
	}
	return fmt.Errorf("no PR with node id %q", nodeID)
}

// OpenIssues is every issue the fake knows that is not a PR, newest
// (highest number) first.
func (f *fakeGitHub) OpenIssues(context.Context) ([]github.Issue, bool, error) {
	if err := f.enter("OpenIssues"); err != nil {
		return nil, false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []github.Issue
	for n := range f.issues {
		if f.prs[n] == nil {
			out = append(out, github.Issue{Number: n, State: "open"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number > out[j].Number })
	return out, false, nil
}
