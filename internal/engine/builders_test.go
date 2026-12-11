package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
)

// builderFixture is a repo whose loop.json names tinker, an App GitHub
// shows publicly with the given permissions.
func builderFixture(t *testing.T, perms map[string]string) *fixture {
	t.Helper()
	fx := newFixture(t)
	fx.e.Builders = []config.Builder{{Name: "tinker", AppID: 41, BotID: 42, BranchPrefix: "tinker/"}}
	fx.gh.loopJSON = strings.Replace(validLoop, `"default_branch": "main",`, `"default_branch": "main", "builders": ["tinker"],`, 1)
	fx.gh.users[42] = github.User{ID: 42, Login: "tinker-minion[bot]", Type: "Bot"}
	fx.gh.apps["tinker-minion"] = github.AppInfo{ID: 41, Slug: "tinker-minion", Permissions: perms}
	fx.discover()
	return fx
}

func lastReason(t *testing.T, fx *fixture, kind string, n int) string {
	t.Helper()
	trs, err := fx.store.Transitions(fx.ctx, fx.item(kind, n).ID)
	if err != nil || len(trs) == 0 {
		t.Fatalf("transitions: %v, %v", trs, err)
	}
	return trs[len(trs)-1].Reason
}

func TestTickAssignsACheckedBuilder(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "checks": "read", "metadata": "read"})
	fx.seed("issue", 12, 0, "unstaffed")
	for i := 0; i < 3 && fx.state("issue", 12) != "building"; i++ {
		fx.tick()
	}
	if got := fx.state("issue", 12); got != "building" {
		t.Fatalf("state %q (%s); want building", got, lastReason(t, fx, "issue", 12))
	}
	if b := fx.item("issue", 12).Builder; b != "tinker" {
		t.Errorf("builder %q; want tinker", b)
	}
	if got := fx.gh.issue(12).labels; !strings.Contains(strings.Join(got, ","), "builder:tinker") {
		t.Errorf("labels %v; want builder:tinker", got)
	}
	if len(fx.lnch.launched) != 0 {
		t.Errorf("launched %v", fx.lnch.launched)
	}
}

func TestBuilderPermissionRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(fx *fixture)
		want  string
	}{
		{"statuses read", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["statuses"] = "read" }, "its App holds statuses: read"},
		{"checks write", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["checks"] = "write" }, "its App holds checks: write"},
		{"actions write", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["actions"] = "write" }, "its App holds actions: write"},
		{"workflows", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["workflows"] = "write" }, "its App holds workflows: write"},
		{"administration", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["administration"] = "read" }, "its App holds administration: read"},
		{"org administration write", func(fx *fixture) {
			fx.gh.apps["tinker-minion"].Permissions["organization_administration"] = "write"
		}, "its App holds organization_administration: write"},
		{"repo custom properties write", func(fx *fixture) {
			fx.gh.apps["tinker-minion"].Permissions["repository_custom_properties"] = "write"
		}, "its App holds repository_custom_properties: write"},
		{"org custom properties read", func(fx *fixture) {
			fx.gh.apps["tinker-minion"].Permissions["organization_custom_properties"] = "read"
		}, "its App holds organization_custom_properties: read"},
		{"two at once, sorted", func(fx *fixture) {
			fx.gh.apps["tinker-minion"].Permissions["workflows"] = "write"
			fx.gh.apps["tinker-minion"].Permissions["actions"] = "write"
		}, "its App holds actions: write, workflows: write"},
		{"odd level", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["statuses"] = "<b>x</b>" }, "its App holds statuses: unknown"},
		{"private App", func(fx *fixture) { delete(fx.gh.apps, "tinker-minion") }, "could not read its App's permissions"},
		{"bot read fails", func(fx *fixture) { fx.gh.setFail("UserByID", errBoom) }, "could not read its bot user 42"},
		{"not a bot", func(fx *fixture) { fx.gh.users[42] = github.User{ID: 42, Login: "tinker"} }, "is not an App's bot user"},
		{"another App", func(fx *fixture) {
			a := fx.gh.apps["tinker-minion"]
			a.ID = 99
			fx.gh.apps["tinker-minion"] = a
		}, "belongs to App 99, not app_id 41"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := builderFixture(t, map[string]string{"contents": "write", "checks": "read"})
			c.setup(fx)
			fx.seed("issue", 12, 0, "unstaffed")
			for i := 0; i < 3 && fx.state("issue", 12) != "needs-human"; i++ {
				fx.tick()
			}
			if got := fx.state("issue", 12); got != "needs-human" {
				t.Fatalf("state %q; want needs-human", got)
			}
			if r := lastReason(t, fx, "issue", 12); !strings.Contains(r, c.want) || strings.Contains(r, "Not Found") {
				t.Errorf("reason %q; want it to contain %q and no raw error", r, c.want)
			}
			if b := fx.item("issue", 12).Builder; b != "" {
				t.Errorf("builder %q recorded for a refusal", b)
			}
		})
	}
}

func TestBuilderCheckIsCached(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "" || len(p) != 1 {
		t.Fatalf("permissions %v; want tinker passed", p)
	}
	// The App widens its permissions: within the TTL chuck still uses
	// its last read, and after it chuck reads again and refuses.
	fx.gh.apps["tinker-minion"].Permissions["workflows"] = "write"
	fx.now = fx.now.Add(builderCheckTTL - time.Second)
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "" {
		t.Errorf("within the TTL: %v", p)
	}
	if n := fx.gh.count("AppBySlug"); n != 1 {
		t.Errorf("AppBySlug called %d times; want 1", n)
	}
	fx.now = fx.now.Add(2 * time.Second)
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "its App holds workflows: write" {
		t.Errorf("after the TTL: %v", p)
	}
	// A clock that went back is not a fresh read.
	fx.now = fx.now.Add(-time.Hour)
	fx.gh.apps["tinker-minion"].Permissions["workflows"] = ""
	delete(fx.gh.apps["tinker-minion"].Permissions, "workflows")
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "" {
		t.Errorf("after the clock went back: %v; want a fresh read", p)
	}
}

func TestNoBuilderReadWithoutBuilders(t *testing.T) {
	fx := newFixture(t)
	fx.discover()
	fx.seed("issue", 12, 0, "ready")
	fx.tick()
	if n := fx.gh.count("AppBySlug"); n != 0 {
		t.Errorf("AppBySlug called %d times for a repo with no builders", n)
	}
}
