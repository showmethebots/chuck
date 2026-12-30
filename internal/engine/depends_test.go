package engine

import (
	"errors"
	"fmt"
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
