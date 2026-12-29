package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/doctor/doctortest"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
)

// report is doctor's report as the repo's page would read it.
func (fx *fixture) report() *doctor.Report {
	fx.t.Helper()
	d, ok, err := fx.store.DoctorOf(fx.ctx, fx.repo.ID)
	if err != nil || !ok {
		fx.t.Fatalf("no doctor report: %v", err)
	}
	var rep doctor.Report
	if err := json.Unmarshal([]byte(d.ReportJSON), &rep); err != nil {
		fx.t.Fatal(err)
	}
	return &rep
}

func (fx *fixture) doctorRow(check string) doctor.Row {
	fx.t.Helper()
	for _, r := range fx.report().Rows {
		if r.Check == check {
			return r
		}
	}
	return doctor.Row{}
}

// approve is a person adding loop:ready, as GitHub delivers it.
func (fx *fixture) approve(n int) {
	fx.t.Helper()
	fx.gh.labelBy(n, loop.LabelReady, human)
	fx.deliver("issues", "labeled", fmt.Sprintf(
		`"issue":{"number":%d,"title":"t","body":"- [ ] AC-1: x"},"label":{"name":"loop:ready"},"sender":{"id":%d,"login":"x"}`, n, human))
}

func (fx *fixture) wantHeld(n int) {
	fx.t.Helper()
	it := fx.item("issue", n)
	if it.State != "ready" || it.Builder != "" {
		fx.t.Fatalf("#%d is %s with builder %q; want ready with none", n, it.State, it.Builder)
	}
	if ls := fx.gh.issue(n).labels; slices.ContainsFunc(ls, func(l string) bool { return strings.HasPrefix(l, "builder:") }) {
		fx.t.Fatalf("labels %v; want no builder label", ls)
	}
}

func (fx *fixture) wantBuilding(n int) {
	fx.t.Helper()
	if it := fx.item("issue", n); it.State != "building" || it.Builder != "tinker" {
		fx.t.Fatalf("#%d is %s with builder %q; want building with tinker", n, it.State, it.Builder)
	}
	if ls := fx.gh.issue(n).labels; !slices.Contains(ls, "builder:tinker") {
		fx.t.Fatalf("labels %v; want builder:tinker", ls)
	}
}

// AC-1 and AC-3: a check that misses holds an approved issue in ready, with
// a WIP slot free, until a tick finds it fixed.
func TestDoctorMissHoldsAnApprovedIssue(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.gh.doctor.File(".github/CODEOWNERS", "* @someone-else\n")
	fx.seed("issue", 12, 0, "awaiting-approval")
	fx.now = fx.now.Add(time.Minute)
	fx.approve(12)
	fx.wantHeld(12)
	if r := fx.doctorRow("CODEOWNERS owner"); r.Status != doctor.Miss || r.Fixer == "" {
		t.Errorf("row %+v; want a miss with who can fix it", r)
	}
	fx.tick()
	fx.wantHeld(12)
	if n := fx.gh.count("AppBySlug"); n != 0 {
		t.Errorf("read the builder's permissions %d times while the repo is held", n)
	}

	fx.gh.doctor.File(".github/CODEOWNERS", "* @"+doctortest.CodeOwner+"\n")
	fx.tick()
	fx.wantBuilding(12)
	if rep := fx.report(); rep.Misses() != 0 {
		t.Errorf("the page still reads %d misses: %+v", rep.Misses(), rep.Rows)
	}
}

// AC-4 and AC-5: rows to review, and what chuck's App may not read, are
// reported and hold nothing.
func TestDoctorReviewAndUncheckedRowsHoldNothing(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.gh.doctor.File(".github/workflows/ci.yml", doctortest.CI+"  extra:\n    if: github.actor == 'x'\n    runs-on: ubuntu-latest\n    steps:\n      - run: make x\n")
	fx.seed("issue", 12, 0, "awaiting-approval")
	fx.now = fx.now.Add(time.Minute)
	fx.approve(12)
	fx.wantBuilding(12)
	if r := fx.doctorRow("required checks"); r.Status != doctor.Review || !strings.Contains(r.Detail, "extra") {
		t.Errorf("row %+v; want a review naming the job", r)
	}
	for _, check := range []string{"secrets", "default branch: no bypass actors", "builder bypass"} {
		if r := fx.doctorRow(check); r.Status != doctor.NotChecked {
			t.Errorf("row %+v; want not checked", r)
		}
	}
}

// AC-6: a read GitHub fails for any reason but the App's permissions is a
// miss until a later tick reads it.
func TestDoctorFailedReadHolds(t *testing.T) {
	const secrets = "/repos/showmethebots/demos/actions/secrets"
	const rulesets = "/repos/showmethebots/demos/rulesets?includes_parents=true&per_page=100"
	for name, c := range map[string]struct {
		path, check, says string
		err               error
	}{
		"a 5xx":                {rulesets, "rulesets", "HTTP 502", &github.APIError{Status: 502, Message: "Bad Gateway"}},
		"no answer":            {rulesets, "rulesets", "could not read the rulesets", errors.New("dial tcp: timeout")},
		"a 5xx on the secrets": {secrets, "secrets", "HTTP 503", &github.APIError{Status: 503, Message: "Unavailable"}},
		"a rate limit":         {secrets, "secrets", "HTTP 403", &github.APIError{Status: 403, Message: "API rate limit exceeded for installation ID 7."}},
		// Rulesets need only metadata: a refusal is never the App's normal state.
		"a refusal it should not get": {rulesets, "rulesets", "HTTP 403", &github.APIError{Status: 403, Message: "Resource not accessible by integration"}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := builderFixture(t, map[string]string{"contents": "write"})
			fx.gh.getErr[c.path] = c.err
			fx.seed("issue", 12, 0, "ready")
			fx.tick()
			fx.wantHeld(12)
			if r := fx.doctorRow(c.check); r.Status != doctor.Miss || !strings.Contains(r.Detail, c.says) {
				t.Errorf("row %+v; want a miss saying %q", r, c.says)
			}
			delete(fx.gh.getErr, c.path)
			fx.tick()
			fx.wantBuilding(12)
		})
	}
}

// AC-7: work already given out is not taken back.
func TestDoctorMissLeavesWorkInProgress(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 12, 0, "ready")
	fx.tick()
	fx.wantBuilding(12)
	fx.seed("issue", 14, 0, "in-pr")
	fx.gh.doctor.File(".github/CODEOWNERS", "* @someone-else\n")
	fx.tick()
	fx.wantBuilding(12)
	if got := fx.state("issue", 14); got != "in-pr" {
		t.Errorf("#14 is %s; want in-pr", got)
	}
	if fx.report().Misses() == 0 {
		t.Error("the tick did not see the miss")
	}
}

// One result serves a tick's items and a burst of deliveries, and no more:
// an approval is decided on the repo as it is.
func TestDoctorResultIsKeptBriefly(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	misses := func(fresh bool) int { return len(fx.e.doctorResult(fx.ctx, rc, fresh).Misses) }
	if misses(false) != 0 {
		t.Fatalf("report %+v; want no miss", fx.report())
	}
	fx.gh.doctor.File(".github/CODEOWNERS", "* @someone-else\n")
	fx.now = fx.now.Add(doctorTTL - time.Second)
	if misses(false) != 0 {
		t.Error("read again within the TTL")
	}
	fx.now = fx.now.Add(2 * time.Second)
	if misses(false) == 0 {
		t.Error("not read again after the TTL")
	}
	fx.gh.doctor.File(".github/CODEOWNERS", "* @"+doctortest.CodeOwner+"\n")
	if misses(true) != 0 {
		t.Error("a tick used an earlier result")
	}
	// Another loop.json is another repo to doctor.
	fx.gh.doctor.File(".github/CODEOWNERS", "* @someone-else\n")
	rc.row.ConfigSHA = "blob2"
	if misses(false) == 0 {
		t.Error("a result outlived the loop.json it was read with")
	}

	// An input that ends mid-read says nothing about the repo.
	before := fx.report()
	ctx, cancel := context.WithCancel(fx.ctx)
	cancel()
	if res := fx.e.doctorResult(ctx, rc, true); res != nil {
		t.Errorf("result %+v from an ended input; want none", res)
	}
	if after := fx.report(); len(after.Rows) != len(before.Rows) {
		t.Error("an ended input's reads were saved")
	}
}

func TestNoDoctorWhereNothingCanBeAssigned(t *testing.T) {
	// No builder named: approved work waits unstaffed, as before.
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "ready")
	fx.tick()
	if got := fx.state("issue", 12); got != "unstaffed" {
		t.Errorf("state %q; want unstaffed", got)
	}
	if n := fx.gh.count("Get"); n != 0 {
		t.Errorf("doctor made %d reads for a repo with no builder", n)
	}
	// WIP full: an approval waits in ready whatever doctor would say.
	fx = builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 12, 0, "building")
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.now = fx.now.Add(time.Minute)
	fx.approve(14)
	fx.wantHeld(14)
	if n := fx.gh.count("Get"); n != 0 {
		t.Errorf("doctor made %d reads with no slot free", n)
	}
}
