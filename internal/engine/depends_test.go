package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
)

// approveBody is a person adding loop:ready to an issue with this body.
func (fx *fixture) approveBody(n int, body string) {
	fx.t.Helper()
	fx.now = fx.now.Add(time.Minute)
	fx.gh.issue(n).body = body
	fx.gh.labelBy(n, loop.LabelReady, human)
	fx.deliver("issues", "labeled", fmt.Sprintf(
		`"issue":{"number":%d,"title":"t","body":%q},"label":{"name":"loop:ready"},"sender":{"id":%d,"login":"x"}`, n, body, human))
}

// #176: an approved issue waits in ready until GitHub says the issue it
// depends on is closed, and the next one goes first.
func TestAnIssueWaitsUntilTheOneItNeedsIsClosed(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.seed("issue", 15, 0, "awaiting-approval")
	fx.approveBody(14, "Depends on: #12\n\n- [ ] AC-1: x")
	fx.wantHeld(14)
	fx.tick()
	fx.wantHeld(14)
	fx.approveBody(15, "- [ ] AC-1: y")
	fx.wantBuilding(15)

	// Taking the line off after the approval frees nothing.
	fx.gh.issue(14).body = "- [ ] AC-1: x"
	fx.tick()
	fx.wantHeld(14)
}

func TestAClosedDependencyFreesAnIssue(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.gh.issue(12).closed = true
	fx.gh.issue(13).missing = true
	fx.approveBody(14, "Depends on: #12, #13")
	fx.wantHeld(14) // #13 answers 404
	fx.gh.issue(13).missing = false
	fx.gh.issue(13).closed = true
	fx.gh.setFail("GetIssue", errors.New("HTTP 502"))
	fx.tick()
	fx.wantHeld(14)
	fx.gh.setFail("GetIssue", nil)
	fx.tick()
	fx.wantBuilding(14)
}

// Already closed when it is approved: assigned at once.
func TestAnApprovalWithItsDependencyClosedIsAssigned(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.gh.issue(12).closed = true
	fx.approveBody(14, "Depends on: #12")
	fx.wantBuilding(14)
}

// A tick reads an issue others depend on once, however many wait for it.
func TestATickReadsADependencyOnce(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	for _, n := range []int{14, 15, 16} {
		fx.seed("issue", n, 0, "awaiting-approval")
		fx.approveBody(n, "Depends on: #12")
	}
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	fx.gh.issue(12).body = "- [ ] AC-1: x"
	before := fx.gh.count("GetIssue")
	for _, n := range []int{14, 15, 16} {
		it := fx.item("issue", n)
		if _, _, err := fx.e.storeFacts(fx.ctx, rc, &it); err != nil {
			t.Fatal(err)
		}
	}
	if n := fx.gh.count("GetIssue") - before; n != 1 {
		t.Errorf("read #12 %d times in one tick; want 1", n)
	}
}

// A plan whose approach was approved stays open on GitHub, so it counts
// once its last part is closed.
func TestAPlanCountsOnceEveryPartIsClosed(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.seed("issue", 20, 0, "closed")
	fx.gh.issue(20).subs = []int{21, 22}
	fx.gh.issue(21).closed = true
	fx.approveBody(14, "## Depends on\n\nThe plan (#20)")
	fx.wantHeld(14)
	fx.gh.issue(22).closed = true
	fx.gh.setFail("SubIssues", errors.New("HTTP 502"))
	fx.tick()
	fx.wantHeld(14)
	fx.gh.setFail("SubIssues", nil)
	// Criteria of its own make it work, not only a plan.
	fx.gh.issue(20).body = "- [ ] AC-1: x"
	fx.tick()
	fx.wantHeld(14)
	fx.gh.issue(20).body = "the approach"
	fx.tick()
	fx.wantBuilding(14)
}

// An open issue with every part closed still waits for a person when the
// loop has not closed it, and a plan with no parts is no plan.
func TestAnOpenIssueIsNotAPlan(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.gh.issue(20).subs = []int{21}
	fx.gh.issue(21).closed = true
	fx.approveBody(14, "Depends on: #20")
	fx.wantHeld(14)
	fx.seed("issue", 20, 0, "closed")
	fx.gh.issue(20).subs = nil
	fx.tick()
	fx.wantHeld(14)
	fx.gh.issue(20).subs = []int{20, 21} // names itself
	fx.tick()
	fx.wantHeld(14)
	// A part in another repo is not this repo's issue of that number.
	fx.gh.issue(20).subs = []int{22}
	fx.gh.issue(22).foreign = true
	fx.tick()
	fx.wantHeld(14)
	fx.gh.issue(22).closed = true
	fx.tick()
	fx.wantBuilding(14)
}

// A part that names its own plan does not wait for it, whatever waits for
// the part: the plan cannot end before it does.
func TestAPartDoesNotWaitForItsPlan(t *testing.T) {
	for name, c := range map[string]struct{ mid, last string }{
		"one names the plan":  {"The first piece of #20 (#21)", "#14"},
		"both name the plan":  {"The first piece of #20 (#21)", "The second piece of #20 (#14)"},
		"at any depth":        {"The first piece of #19 (#21)", "#14, for #19"},
		"nobody names a plan": {"#21", "#14"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := builderFixture(t, map[string]string{"contents": "write"})
			fx.gh.loopJSON, fx.gh.loopSHA = strings.Replace(fx.gh.loopJSON, `"wip_limit": 1`, `"wip_limit": 2`, 1), "blob2"
			fx.discover()
			fx.seed("issue", 19, 0, "closed")
			fx.seed("issue", 20, 0, "closed")
			fx.gh.issue(19).subs = []int{25, 20} // #25 is open, and read first
			fx.gh.issue(20).subs = []int{21, 14, 22}
			fx.seed("issue", 22, 0, "awaiting-approval")
			fx.approveBody(22, "## Depends on\n\n"+c.last)
			fx.wantHeld(22)
			fx.seed("issue", 14, 0, "awaiting-approval")
			fx.approveBody(14, "## Depends on\n\n"+c.mid)
			fx.wantHeld(14) // #21 is open
			fx.gh.issue(21).closed = true
			fx.tick()
			fx.wantBuilding(14)
			fx.wantHeld(22)
			fx.gh.issue(14).closed = true
			fx.tick()
			fx.wantBuilding(22)
		})
	}
}

// Its plan holds a part no more before its approach is approved, but does
// when it has criteria, and so work, of its own.
func TestAPartOfAPlanNotApproved(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.seed("issue", 20, 0, "awaiting-approval")
	fx.gh.issue(20).subs = []int{21, 14}
	fx.gh.issue(20).body = "- [ ] AC-1: x"
	fx.gh.issue(21).closed = true
	fx.approveBody(14, "Depends on: the first piece of #20 (#21)")
	fx.wantHeld(14)
	fx.gh.issue(20).body = "the approach"
	fx.tick()
	fx.wantBuilding(14)
}

// An open issue with many parts costs the one that names it a read or two,
// not one for each part, so it holds nobody else.
func TestABigOpenPlanIsNotReadThrough(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.seed("issue", 20, 0, "closed")
	for n := range 50 {
		fx.seed("issue", 100+n, 0, "closed")
		fx.gh.issue(20).subs = append(fx.gh.issue(20).subs, 100+n)
	}
	fx.approveBody(14, "Depends on: #20")
	fx.wantHeld(14)
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	before := fx.gh.count("GetIssue") + fx.gh.count("SubIssues")
	var f loop.Facts
	fx.e.readDepends(fx.ctx, rc, &f, 14, "Depends on: #20")
	// #20, #14, and the parts of #20 and of its first.
	if n := fx.gh.count("GetIssue") + fx.gh.count("SubIssues") - before; n != 4 || len(f.DependsClosed)+len(f.OwnPlans) != 0 {
		t.Errorf("%d reads for one open plan, facts %+v; want 4 and none", n, f)
	}
}

// One issue with a long list holds only itself, and costs one read.
func TestALongListHoldsNobodyElse(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.seed("issue", 14, 0, "awaiting-approval")
	fx.seed("issue", 15, 0, "awaiting-approval")
	fx.gh.issue(12).closed = true
	list := "Depends on:"
	for n := range loop.MaxDepends {
		list += fmt.Sprintf(" #%d", 100+n)
	}
	before := fx.gh.count("GetIssue")
	fx.approveBody(14, list)
	fx.wantHeld(14)
	if n := fx.gh.count("GetIssue") - before; n > 3 { // the approval's own reads, and #100
		t.Errorf("an approval read %d issues; want it to stop at the first open one", n)
	}
	fx.approveBody(15, "Depends on: #12")
	fx.wantBuilding(15)
}

// What reading dependencies may take is shared by one input's reads.
func TestDependsTimeIsSpentOnce(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	fx.gh.issue(12).closed = true
	rc.dependsSpent = dependsTime
	var f loop.Facts
	fx.e.readDepends(fx.ctx, rc, &f, 14, "Depends on: #12")
	if len(f.DependsClosed) != 0 {
		t.Errorf("read %v with no time left", f.DependsClosed)
	}
}
