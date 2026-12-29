package loop

import (
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

// The approved body is recorded whether the item waits in ready or a free
// slot takes it in the same result.
func TestApprovalKeepsTheBodyThroughStartNext(t *testing.T) {
	body := "- [ ] AC-1: it works"
	for name, c := range map[string]struct {
		active int
		to     State
	}{
		"waits":         {1, StateReady},
		"taken at once": {0, StateBuilding},
	} {
		t.Run(name, func(t *testing.T) {
			in := dash(ActionApprove, nil)
			in.Facts = Facts{ActiveCount: c.active, ApprovalBody: &body,
				BuilderPermissions: map[string]string{"tinker": ""}, Doctor: &DoctorResult{}}
			res := Transition(issue(12, StateAwaitingApproval), repo,
				loopCfg(func(cfg *config.Loop) { cfg.WIPLimit = 1 }), in, now)
			if len(res.Changes) != 1 || res.Changes[0].To != c.to || res.Changes[0].Criteria != &body {
				t.Fatalf("changes %+v; want one to %s carrying the approved body", res.Changes, c.to)
			}
		})
	}
}
