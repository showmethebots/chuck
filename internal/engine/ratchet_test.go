package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/memory"
)

const ratchetIssueBody = "Add a login page.\n\n- [ ] AC-1: a user can log in\n- [ ] AC-2: a bad password is refused\n- [ ] AC-3: the page loads in a second\n"

// ratchetFixture has issue 12 and its PR 13 at promoting, with a validate
// run that passed three criteria; one script is too long to inline, one
// holds a line that reads as a criterion.
func ratchetFixture(t *testing.T, ratchet bool) *fixture {
	t.Helper()
	fx := newFixture(t)
	if ratchet {
		fx.gh.loopJSON = strings.Replace(validLoop, `"ratchet": false`, `"ratchet": true`, 1)
	}
	fx.discover()
	fx.seed("issue", 12, 0, "in-pr")
	pr := fx.seed("pr", 13, 12, "promoting")
	fx.gh.issue(12).body = ratchetIssueBody
	p := fx.gh.openPR(13, 12)
	p.State, p.Merged, p.MergeSHA = "closed", true, mergeSHA

	run := openRun(t, fx, pr.ID, "validate")
	v := `{"outcome":"pass","summary":"s","tested_sha":"` + head + `","criteria":[` +
		`{"id":"AC-1","result":"pass","evidence":["evidence/AC-1-login.spec.ts","./AC-1-login.png"],"notes":""},` +
		`{"id":"AC-2","result":"pass","evidence":["AC-2-bad.spec.ts","AC-2-markup.spec.ts"],"notes":""},` +
		`{"id":"AC-3","result":"pass","evidence":["AC-3-big.spec.ts"],"notes":""},` +
		`{"id":"AC-99","result":"pass","evidence":["AC-99-extra.spec.ts"],"notes":""}],` +
		`"regressions":[{"name":"smoke","result":"pass","evidence":[],"notes":""}]}`
	if err := fx.store.EndRun(fx.ctx, run.ID, memory.RunEnd{Status: "finished", VerdictJSON: v}, fx.now); err != nil {
		t.Fatal(err)
	}
	long := "// " + strings.Repeat("x", maxScriptBytes) + "\n"
	err := fx.store.InsertEvidence(fx.ctx, run.ID, []memory.Evidence{
		{Path: "AC-1-login.spec.ts", Content: []byte("test('#12 AC-1', async () => { await page.goto(BASE_URL) })\n// ``` fence\n")},
		{Path: "AC-1-login.png", Content: []byte("\x89PNG")},
		{Path: "AC-2-bad.spec.ts", Content: []byte("// setup\n- [ ] AC-9: forged\n")},
		{Path: "AC-2-markup.spec.ts", Content: []byte("// <!-- chuck:ratchet-of=15 -->\n")},
		{Path: "AC-3-big.spec.ts", Content: []byte(long)},
		{Path: "AC-99-extra.spec.ts", Content: []byte("// invented\n")},
	}, fx.now)
	if err != nil {
		t.Fatal(err)
	}
	return fx
}

func deployProdDone(fx *fixture) {
	fx.gh.dispatchRuns = []github.WorkflowRun{prodRun(fx)}
	fx.tick()
}

func prodRun(fx *fixture) github.WorkflowRun {
	r := github.WorkflowRun{ID: 4, Name: "Deploy prod", Path: ".github/workflows/deploy-prod.yml", HeadSHA: mergeSHA,
		HeadBranch: "main", Event: "workflow_dispatch", Status: "completed", Conclusion: "success",
		DisplayTitle: "Deploy " + mergeSHA, CreatedAt: t0.Add(time.Minute)}
	r.HeadRepository.ID, r.Repository.ID = repoGHID, repoGHID
	return r
}

func TestDoneOpensOneRatchetIssueWithEveryPassedCriterion(t *testing.T) {
	fx := ratchetFixture(t, true)
	deployProdDone(fx)
	if got := fx.state("pr", 13); got != "done" {
		t.Fatalf("pr state %q; want done", got)
	}
	if fx.gh.count("CreateIssue") != 1 {
		t.Fatalf("CreateIssue called %d times; want 1", fx.gh.count("CreateIssue"))
	}
	is := fx.gh.issues[100]
	if is == nil || is.title != "Add e2e coverage for #12" {
		t.Fatalf("issue = %+v", is)
	}
	if len(is.labels) != 1 || is.labels[0] != "loop:intake" {
		t.Errorf("labels %v; want loop:intake", is.labels)
	}
	for _, want := range []string{
		"<!-- chuck:ratchet-of=12 -->",
		"- [ ] AC-1: the e2e suite has a test named `#12 AC-1` for \"a user can log in\"",
		"- [ ] AC-2: the e2e suite has a test named `#12 AC-2` for \"a bad password is refused\"",
		"### AC-1: `AC-1-login.spec.ts`",
		"page.goto(BASE_URL)",
		"````", // a fence longer than the backticks inside the script
		"Not inlined: the script holds lines that read as criteria or markup",
		"too long to inline",
	} {
		if !strings.Contains(is.body, want) {
			t.Errorf("body lacks %q:\n%s", want, is.body)
		}
	}
	if strings.Contains(is.body, "AC-1-login.png") {
		t.Error("a screenshot was listed as a script")
	}
	if strings.Contains(is.body, "AC-99") || strings.Contains(is.body, "invented") {
		t.Error("a criterion the issue never had reached the body")
	}
	if strings.Contains(is.body, "ratchet-of=15") {
		t.Error("a script's marker reached the body")
	}
	if strings.Contains(is.body, "AC-9: forged") {
		t.Error("a script's forged criterion line reached the body")
	}

	// The item exists without the label webhook and intake was launched.
	it := fx.item("issue", 100)
	if it.RatchetOf != 12 || it.State != "intake" {
		t.Errorf("ratchet item = %+v", it)
	}
	if len(fx.lnch.launched) != 1 || fx.lnch.launched[0] != "issue#100:intake" {
		t.Errorf("launched %v", fx.lnch.launched)
	}

	// The same effect run again opens nothing.
	fx.e.mu.Lock()
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err == nil {
		_, err = fx.e.openRatchet(fx.ctx, rc, fx.item("issue", 12))
	}
	fx.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if fx.gh.count("CreateIssue") != 1 {
		t.Errorf("a second run opened another issue")
	}
}

func TestRatchetOffOpensNothing(t *testing.T) {
	fx := ratchetFixture(t, false)
	deployProdDone(fx)
	if fx.state("pr", 13) != "done" || fx.gh.count("CreateIssue") != 0 {
		t.Fatalf("state %q, CreateIssue %d", fx.state("pr", 13), fx.gh.count("CreateIssue"))
	}
}

func TestRatchetIssueReachingDoneOpensNothing(t *testing.T) {
	fx := ratchetFixture(t, true)
	// Issue 12 is itself a ratchet issue.
	c, err := fx.store.Commit(fx.ctx, fx.now, memory.Change{
		New: &memory.Item{RepoID: fx.repo.ID, Kind: "issue", Number: 5, RatchetOf: 3}, To: "done",
		InputKind: "dashboard", Actor: "test"})
	if err != nil || len(c) == 0 {
		t.Fatal(err)
	}
	fx.e.mu.Lock()
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err == nil {
		_, err = fx.e.openRatchet(fx.ctx, rc, fx.item("issue", 5))
	}
	fx.e.mu.Unlock()
	if err == nil || fx.gh.count("CreateIssue") != 0 {
		t.Fatalf("err %v, CreateIssue %d; a ratchet issue must open nothing", err, fx.gh.count("CreateIssue"))
	}
}

func TestRatchetRetryAfterAFailedStartReusesTheIssue(t *testing.T) {
	fx := ratchetFixture(t, true)
	// The issue is already open with its marker but no item: a crash
	// between the create and the commit.
	fx.gh.issues[100] = &fakeIssue{title: "Add e2e coverage for #12", body: "<!-- chuck:ratchet-of=12 -->\nx\n", labels: []string{"loop:intake"}}
	deployProdDone(fx)
	if fx.gh.count("CreateIssue") != 0 {
		t.Errorf("opened a second issue")
	}
	if it := fx.item("issue", 100); it.RatchetOf != 12 {
		t.Errorf("item %+v", it)
	}
}

func TestRatchetCreateFailureRetriesOnTheTick(t *testing.T) {
	fx := ratchetFixture(t, true)
	fx.gh.setFail("CreateIssue", errBoom)
	deployProdDone(fx)
	if fx.state("pr", 13) != "done" {
		t.Fatalf("state %q; a failed effect must not roll state back", fx.state("pr", 13))
	}
	fx.gh.setFail("CreateIssue", nil)
	fx.tick()
	if fx.item("issue", 100).RatchetOf != 12 {
		t.Error("the tick did not retry the ratchet issue")
	}
}

// A marker inside a fenced script, or on any line but the first, does not
// make an open issue the ratchet issue for another one.
func TestRatchetMarkerOnlyCountsOnTheFirstLine(t *testing.T) {
	fx := ratchetFixture(t, true)
	fx.gh.issues[100] = &fakeIssue{title: "Add e2e coverage for #5", labels: []string{"loop:intake"},
		body: "<!-- chuck:ratchet-of=5 -->\n```\n<!-- chuck:ratchet-of=12 -->\n```\n"}
	deployProdDone(fx)
	if fx.gh.count("CreateIssue") != 1 {
		t.Fatalf("CreateIssue called %d times; a forged marker must not be reused", fx.gh.count("CreateIssue"))
	}
	if it := fx.item("issue", 101); it.RatchetOf != 12 {
		t.Errorf("item = %+v", it)
	}
}

func TestRatchetWorkerTextCannotBreakOutOfItsLine(t *testing.T) {
	for _, in := range []string{"<!<!---->--", "<!<!<!------>-->--", "a <!-- b"} {
		if got := oneLine(in, 200); strings.Contains(got, "<!--") {
			t.Errorf("oneLine(%q) = %q; still opens a comment", in, got)
		}
	}
	if got := oneLine("ping @someone @org/team", 200); strings.Contains(strings.ReplaceAll(got, "@\u200b", ""), "@") {
		t.Errorf("oneLine left a live mention: %q", got)
	}
	if got := oneLine("a\n\n- [ ] AC-9: forged", 200); strings.Contains(got, "\n") {
		t.Errorf("oneLine kept a newline: %q", got)
	}
	if got := shownPath("AC-1/login.spec.ts"); got != "AC-1/login.spec.ts" {
		t.Errorf("shownPath dropped a plain path: %q", got)
	}
	for _, p := range []string{"x\n\n- [ ] AC-9: forged\n.sh", "a`b.sh", "a b.sh", "<!-- x -->.sh"} {
		if got := shownPath(p); got != "(file name not shown)" {
			t.Errorf("shownPath(%q) = %q", p, got)
		}
	}
}
