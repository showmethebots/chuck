package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/powers"
)

const testCharter = "# Charter\n\n```charter\nversion: 1\nhosts: [api.good.io]\ndependencies: [hono]\n```\n"

func powersOf(t *testing.T, fx *fixture, n int) (memory.Powers, powers.Report) {
	t.Helper()
	p, ok, err := fx.store.LatestPowers(fx.ctx, fx.item(memory.KindPR, n).ID)
	if err != nil || !ok {
		t.Fatalf("no report: %v", err)
	}
	var r powers.Report
	if err := json.Unmarshal([]byte(p.ReportJSON), &r); err != nil {
		t.Fatal(err)
	}
	return p, r
}

func TestPowersScanStoresAReportPerHead(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 5, 0, "building")
	fx.seed(memory.KindPR, 6, 5, "awaiting-merge")
	pr := fx.gh.openPR(6, 5)
	pr.Base.SHA = "base1"
	fx.gh.files[6] = []github.File{
		{Name: "src/a.ts", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n x\n+fetch(\"https://api.good.io/x\"); fetch(\"https://api.evil.io\")"},
		{Name: "package.json", Status: "modified", Patch: "@@ -1 +1 @@\n-{}\n+{}"},
	}
	// Manifests are compared at the merge base, what the patches are
	// against, not at the base branch's tip (which has since dropped
	// left-pad: at its tip the PR would seem to add it).
	fx.gh.mergeBase = "mb1"
	fx.gh.blobs["package.json@base1"] = github.Blob{SHA: "p0", Content: []byte(`{"dependencies":{}}`)}
	fx.gh.blobs["package.json@mb1"] = github.Blob{SHA: "p1", Content: []byte(`{"dependencies":{"left-pad":"1"}}`)}
	fx.gh.blobs["package.json@"+head] = github.Blob{SHA: "p2", Content: []byte(`{"dependencies":{"hono":"^4","left-pad":"1"}}`)}

	// A read that fails saves nothing; the next tick tries again.
	fx.gh.readErr["package.json@"+head] = &github.APIError{Status: 502, Message: "bad gateway"}
	fx.tick()
	if _, ok, _ := fx.store.LatestPowers(fx.ctx, fx.item(memory.KindPR, 6).ID); ok {
		t.Fatal("a failed read was saved as the head's report")
	}
	delete(fx.gh.readErr, "package.json@"+head)

	// No charter yet: the report says so and lists everything.
	fx.tick()
	p, r := powersOf(t, fx, 6)
	if p.HeadSHA != head || r.Verdict != powers.VerdictNoCharter || len(r.Findings) != 3 {
		t.Fatalf("%+v %+v", p, r)
	}

	// The same head and charter are not scanned again.
	files := fx.gh.count("PRFiles")
	fx.tick()
	if fx.gh.count("PRFiles") != files {
		t.Error("scanned the same head twice")
	}

	// A charter on the default branch: scanned again against it.
	fx.gh.blobs[powers.CharterPath+"@main"] = github.Blob{SHA: "c1", Content: []byte(testCharter)}
	fx.tick()
	p, r = powersOf(t, fx, 6)
	if p.CharterSHA != "c1" || r.Verdict != powers.VerdictOutside {
		t.Fatalf("%+v %+v", p, r)
	}
	for _, f := range r.Findings {
		if want := f.What == "api.good.io" || f.What == "hono"; f.Inside != want {
			t.Errorf("%+v", f)
		}
		if f.What == "left-pad" {
			t.Errorf("a dependency the merge base had: %+v", f)
		}
	}

	// A new head gets its own report; the old one stays.
	pr.Head.SHA = newHead
	fx.gh.files[6] = []github.File{{Name: "src/a.ts", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n x\n+fetch(\"https://api.good.io/y\")"}}
	fx.tick()
	p, r = powersOf(t, fx, 6)
	if p.HeadSHA != newHead || r.Verdict != powers.VerdictInside {
		t.Fatalf("%+v %+v", p, r)
	}
	if _, ok, _ := fx.store.PowersOf(fx.ctx, fx.item(memory.KindPR, 6).ID, head); !ok {
		t.Error("the old head's report is gone")
	}
}

func TestPowersScanIsShadow(t *testing.T) {
	// The same PR with and without a report that says it is far outside
	// the charter moves the same way: the check decides nothing.
	run := func(withCharter bool) (string, []int) {
		fx := newFixture(t)
		fx.discover()
		fx.seed(memory.KindIssue, 5, 0, "building")
		fx.seed(memory.KindPR, 6, 5, "awaiting-merge")
		fx.gh.openPR(6, 5)
		fx.gh.files[6] = []github.File{{Name: "migrations/1.sql", Status: "added", Patch: "@@ -0,0 +1 @@\n+DROP TABLE cards;"}}
		if withCharter {
			fx.gh.blobs[powers.CharterPath+"@main"] = github.Blob{SHA: "c1", Content: []byte(testCharter)}
		}
		fx.tick()
		fx.tick()
		if _, r := powersOf(t, fx, 6); withCharter && r.Verdict != powers.VerdictOutside {
			t.Errorf("verdict %s", r.Verdict)
		}
		return fx.state(memory.KindPR, 6), []int{fx.gh.count("SetStatus"), fx.gh.count("Comment"),
			fx.gh.count("AddLabel"), fx.gh.count("RemoveLabel"), fx.gh.count("CreateIssue")}
	}
	s1, n1 := run(false)
	s2, n2 := run(true)
	if s1 != s2 || !slices.Equal(n1, n2) {
		t.Errorf("without a charter %s/%v, with %s/%v", s1, n1, s2, n2)
	}
}

func TestPowersScanSkipsClosedAndTerminal(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindPR, 7, 0, "done")
	pr := fx.gh.openPR(8, 0)
	fx.seed(memory.KindPR, 8, 0, "awaiting-merge")
	pr.State = "closed"
	fx.gh.openPR(7, 0)
	fx.tick()
	for _, n := range []int{7, 8} {
		if _, ok, _ := fx.store.LatestPowers(fx.ctx, fx.item(memory.KindPR, n).ID); ok {
			t.Errorf("PR %d scanned", n)
		}
	}
}

// A charter that is there but not a plain file is a report, once, and not
// the one a repo with no charter gets.
func TestPowersSymlinkedCharterIsReported(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindPR, 6, 0, "awaiting-merge")
	fx.gh.openPR(6, 0)
	fx.tick()
	if _, r := powersOf(t, fx, 6); r.Verdict != powers.VerdictNoCharter {
		t.Fatalf("%+v", r)
	}
	fx.gh.readErr[powers.CharterPath+"@main"] = fmt.Errorf("charter resolves to x: %w", github.ErrNotAFile)
	fx.tick()
	if _, r := powersOf(t, fx, 6); r.Verdict != powers.VerdictBadCharter || !strings.Contains(r.CharterErr, "not a plain file") {
		t.Fatalf("%+v", r)
	}
	files := fx.gh.count("PRFiles")
	fx.tick()
	if fx.gh.count("PRFiles") != files {
		t.Error("scanned the same head again")
	}
}

func TestPowersCharterReadFailureScansNothing(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindPR, 6, 0, "awaiting-merge")
	fx.gh.openPR(6, 0)
	fx.gh.setFail("ReadFile", &github.APIError{Status: 500, Message: "boom"})
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	fx.e.syncPowers(fx.ctx, rc, []memory.Item{fx.item(memory.KindPR, 6)})
	if _, ok, _ := fx.store.LatestPowers(fx.ctx, fx.item(memory.KindPR, 6).ID); ok {
		t.Error("scanned without knowing the charter")
	}
}

func TestPowersLargeManifestIsNeverFetched(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindPR, 6, 0, "awaiting-merge")
	pr := fx.gh.openPR(6, 0)
	pr.Base.SHA = "base1"
	fx.gh.files[6] = []github.File{{Name: "package.json", Status: "modified", Patch: "@@ -1 +1 @@\n-{}\n+{}"}}
	fx.gh.blobs["package.json@base1"] = github.Blob{SHA: "p1", Content: []byte(`{}`)}
	fx.gh.large["package.json@"+head] = "p2"
	fx.tick()
	_, r := powersOf(t, fx, 6)
	if len(r.Findings) != 1 || r.Findings[0].Kind != powers.KindUnread || r.Findings[0].Note != "too large to read whole" {
		t.Errorf("%+v", r.Findings)
	}
}

func TestPowersSymlinkedManifestIsNamedNotRetried(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindPR, 6, 0, "awaiting-merge")
	pr := fx.gh.openPR(6, 0)
	pr.Base.SHA = "base1"
	fx.gh.files[6] = []github.File{{Name: "package.json", Status: "added", Patch: "@@ -0,0 +1 @@\n+x"}}
	fx.gh.readErr["package.json@"+head] = fmt.Errorf("package.json resolves to x: %w", github.ErrNotAFile)
	fx.tick()
	_, r := powersOf(t, fx, 6)
	if len(r.Findings) != 1 || r.Findings[0].Kind != powers.KindUnread {
		t.Errorf("%+v", r.Findings)
	}
}

// Scans that answer slowly end the tick's scans too: the engine waits for
// them. The next tick goes on with the rest.
func TestSlowPowersScansWaitForTheNextTick(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	for n := 6; n < 10; n++ {
		fx.seed(memory.KindPR, n, 0, "awaiting-merge")
		fx.gh.openPR(n, 0)
	}
	calls := 0
	fx.e.Scan = func(_ context.Context, in powers.Input) (powers.Report, error) {
		calls++
		fx.now = fx.now.Add(powersTime * 2 / 3)
		return powers.Scan(in), nil
	}
	for _, want := range []int{2, 4, 4} {
		if fx.tick(); calls != want {
			t.Fatalf("%d scans so far; want %d", calls, want)
		}
	}
}

// The check runs elsewhere (wardenproc). Trouble there is tried again; one
// that died of a PR is that PR's report, and ends the tick's scans, which
// wait for it.
func TestPowersCheckThatDies(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	for _, n := range []int{6, 7} {
		fx.seed(memory.KindPR, n, 0, "awaiting-merge")
		fx.gh.openPR(n, 0)
		fx.gh.files[n] = []github.File{{Name: fmt.Sprintf("src/%d.ts", n), Status: "added", Patch: "@@ -0,0 +1 @@\n+x"}}
	}
	var log bytes.Buffer
	fx.e.Log = slog.New(slog.NewTextHandler(&log, nil))
	trouble, calls := true, 0
	fx.e.Scan = func(_ context.Context, in powers.Input) (powers.Report, error) {
		calls++
		if trouble {
			return powers.Report{}, errors.New("cannot start")
		}
		if in.Changes[0].Path == "src/6.ts" {
			return powers.Unfinished(in, "crashed", "exit status 2: panic: boom"), nil
		}
		return powers.Scan(in), nil
	}
	has := func(n int) bool {
		_, ok, _ := fx.store.LatestPowers(fx.ctx, fx.item(memory.KindPR, n).ID)
		return ok
	}
	if fx.tick(); has(6) || has(7) {
		t.Error("saved a report of a check that never ran")
	}
	trouble = false
	if fx.tick(); !has(6) || has(7) {
		t.Errorf("6 has a report: %t, 7: %t; want only 6, whose check died", has(6), has(7))
	}
	if _, r := powersOf(t, fx, 6); r.Verdict != powers.VerdictNoCharter || len(r.Findings) != 1 || r.Findings[0].Note != "the check crashed on it" {
		t.Errorf("%+v", r)
	}
	calls = 0
	fx.tick()
	if fx.tick(); !has(7) || calls != 1 {
		t.Errorf("7 has a report: %t after %d more calls, want one", has(7), calls)
	}
	if n := strings.Count(log.String(), "panic: boom"); n != 1 {
		t.Errorf("the log says how it died %d times", n)
	}
}

// What the manifests hold together is bounded, past which the rest are said
// not to be read.
func TestPowersReadsOnlySoMuch(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindPR, 6, 0, "awaiting-merge")
	fx.gh.openPR(6, 0).Base.SHA = "base1"
	fx.gh.mergeBase, fx.gh.files[6] = "mb1", nil
	big := []byte("module m\n" + strings.Repeat("// filler\n", 100_000))
	for i := range 8 {
		name := fmt.Sprintf("%d/go.mod", i)
		fx.gh.files[6] = append(fx.gh.files[6], github.File{Name: name, Status: "added", Patch: "@@ -0,0 +1 @@\n+module m"})
		fx.gh.blobs[name+"@"+head] = github.Blob{SHA: name, Content: big}
	}
	fx.tick()
	_, r := powersOf(t, fx, 6)
	if len(r.Findings) != 3 || r.Findings[0].Kind != powers.KindUnread { // five are over 4 MB
		t.Errorf("%+v", r.Findings)
	}
}
