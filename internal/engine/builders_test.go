package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	fx.e.sleepFn = func(context.Context, time.Duration) error { return nil }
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
		{"statuses write", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["statuses"] = "write" }, "its App holds statuses: write"},
		{"statuses admin", func(fx *fixture) { fx.gh.apps["tinker-minion"].Permissions["statuses"] = "admin" }, "its App holds statuses: admin"},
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
		{"App cannot be read", func(fx *fixture) { delete(fx.gh.apps, "tinker-minion") }, "could not read its App's permissions"},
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

// apiErr is GitHub answering a read of the tinker App with status.
func apiErr(status int) error {
	return &github.APIError{Status: status, Method: "GET", Path: "/apps/tinker-minion", Message: http.StatusText(status)}
}

func TestBuilderReadRetriesABlip(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusTooManyRequests, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			fx := builderFixture(t, map[string]string{"contents": "write"})
			var waits []time.Duration
			fx.e.sleepFn = func(_ context.Context, d time.Duration) error {
				waits = append(waits, d)
				fx.gh.setFail("AppBySlug", nil) // GitHub recovers
				return nil
			}
			fx.gh.setFail("AppBySlug", apiErr(status))
			fx.seed("issue", 12, 0, "unstaffed")
			for i := 0; i < 3 && fx.state("issue", 12) != "building"; i++ {
				fx.tick()
			}
			if got := fx.state("issue", 12); got != "building" {
				t.Fatalf("state %q (%s); want building after a retry", got, lastReason(t, fx, "issue", 12))
			}
			if n := fx.gh.count("AppBySlug"); n != 2 {
				t.Errorf("AppBySlug called %d times; want 2", n)
			}
			if len(waits) != 1 || waits[0] != builderReadWaits[0] {
				t.Errorf("waits %v; want [%v]", waits, builderReadWaits[0])
			}
		})
	}
}

func TestBuilderReadFailureIsCachedBriefly(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	fx.gh.setFail("UserByID", errBoom)
	if p := fx.e.builderPermissions(fx.ctx, rc); !strings.Contains(p["tinker"], "could not read its bot user") {
		t.Fatalf("permissions %v; want a read refusal", p)
	}
	if n, want := fx.gh.count("UserByID"), 1+len(builderReadWaits); n != want {
		t.Errorf("UserByID called %d times; want %d", n, want)
	}
	// GitHub recovers. Within builderRetryTTL the failure stands, so an
	// outage costs one read per builder, not one per item; after it chuck
	// reads again, well inside builderCheckTTL.
	fx.gh.setFail("UserByID", nil)
	fx.now = fx.now.Add(builderRetryTTL - time.Second)
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] == "" {
		t.Errorf("within builderRetryTTL: %v; want the failure to stand", p)
	}
	if n, want := fx.gh.count("UserByID"), 1+len(builderReadWaits); n != want {
		t.Errorf("UserByID called %d times within builderRetryTTL; want %d", n, want)
	}
	fx.now = fx.now.Add(2 * time.Second)
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "" {
		t.Errorf("after GitHub recovered: %v; want tinker passed", p)
	}
}

func TestBuilderReadAnswersAreNotRetried(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.e.sleepFn = func(context.Context, time.Duration) error {
		t.Error("slept before retrying an answer")
		return nil
	}
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	// A private App is GitHub's 404: one read, and it is cached.
	delete(fx.gh.apps, "tinker-minion")
	for i := 0; i < 2; i++ {
		if p := fx.e.builderPermissions(fx.ctx, rc); !strings.Contains(p["tinker"], "could not read its App's permissions") {
			t.Fatalf("permissions %v; want a read refusal", p)
		}
	}
	if n := fx.gh.count("AppBySlug"); n != 1 {
		t.Errorf("AppBySlug called %d times; want 1", n)
	}
}

func TestBuilderReadStopsWhenTheContextEnds(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.e.sleepFn = func(context.Context, time.Duration) error { return context.Canceled }
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	fx.gh.setFail("AppBySlug", apiErr(http.StatusServiceUnavailable))
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] == "" {
		t.Fatalf("permissions %v; want a refusal", p)
	}
	if n := fx.gh.count("AppBySlug"); n != 1 {
		t.Errorf("AppBySlug called %d times; want 1", n)
	}
}

func TestTransientRead(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{apiErr(500), true},
		{apiErr(502), true},
		{apiErr(429), true},
		{apiErr(403), true},
		{apiErr(404), false},
		{apiErr(401), false},
		{apiErr(422), false},
		{errBoom, true},
		{context.Canceled, false},
		{context.DeadlineExceeded, true}, // a timeout: no answer, trusted briefly
		{errors.Join(errBoom, context.Canceled), false},
	}
	for _, c := range cases {
		if got := transientRead(c.err); got != c.want {
			t.Errorf("transientRead(%v) = %v; want %v", c.err, got, c.want)
		}
	}
}

func TestEngineSleepEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := (&Engine{}).sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep err %v; want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Error("sleep did not end with its context")
	}
	if err := (&Engine{}).sleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("sleep err %v", err)
	}
}

// cmd/chuck sets no Now, so the check must use the engine's clock helper.
func TestBuilderCheckWithoutAClock(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.e.Now = nil
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "" {
		t.Errorf("permissions %v; want tinker passed", p)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "Client.Timeout exceeded" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// Unwrap is what makes a real http.Client timeout match
// context.DeadlineExceeded too.
func (timeoutErr) Unwrap() error { return context.DeadlineExceeded }

func TestBuilderReadDoesNotRetryATimeout(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	fx.e.sleepFn = func(context.Context, time.Duration) error {
		t.Error("slept before retrying a timeout")
		return nil
	}
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	fx.gh.setFail("AppBySlug", fmt.Errorf("get app: %w", timeoutErr{}))
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] == "" {
		t.Fatalf("permissions %v; want a refusal", p)
	}
	if n := fx.gh.count("AppBySlug"); n != 1 {
		t.Errorf("AppBySlug called %d times; want 1", n)
	}
	if !transientRead(timeoutErr{}) {
		t.Error("a timeout is not transient")
	}
	// It is cached only briefly.
	if c := fx.e.builderChecks[42]; c.ttl != builderRetryTTL {
		t.Errorf("cached for %v; want %v", c.ttl, builderRetryTTL)
	}
}

// A real client timeout, from a server that never answers, is transient.
func TestTransientReadOfARealClientTimeout(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hang }))
	defer srv.Close()
	defer close(hang)
	c := &http.Client{Timeout: 50 * time.Millisecond}
	_, err := c.Get(srv.URL)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v; want a client timeout", err)
	}
	if !timedOut(err) || !transientRead(err) {
		t.Errorf("timedOut %v, transientRead %v; want both true", timedOut(err), transientRead(err))
	}
}

// A read cut short by its input's context ending is not cached, so it
// cannot refuse the builder to every other input.
func TestBuilderReadOfAnEndedInputIsNotCached(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write"})
	rc, err := fx.e.openRepo(fx.ctx, fx.repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(fx.ctx)
	cancel()
	fx.gh.setFail("UserByID", context.Canceled)
	if p := fx.e.builderPermissions(ctx, rc); p["tinker"] == "" {
		t.Fatalf("permissions %v; want a refusal", p)
	}
	if _, ok := fx.e.builderChecks[42]; ok {
		t.Fatal("cached a read whose input ended")
	}
	fx.gh.setFail("UserByID", nil)
	if p := fx.e.builderPermissions(fx.ctx, rc); p["tinker"] != "" {
		t.Errorf("next input: %v; want tinker passed", p)
	}
}

// A shared builder App holds statuses: read (#95). Reading a commit's
// statuses cannot forge chuck/loop, so chuck assigns it; the same App with
// statuses write, or a level chuck does not know, stays refused.
func TestBuilderWithStatusesReadPasses(t *testing.T) {
	fx := builderFixture(t, map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "checks": "read", "actions": "read", "statuses": "read", "metadata": "read"})
	fx.seed("issue", 12, 0, "unstaffed")
	for i := 0; i < 3 && fx.state("issue", 12) != "building"; i++ {
		fx.tick()
	}
	if got := fx.state("issue", 12); got != "building" {
		t.Fatalf("state %q (%s); want building", got, lastReason(t, fx, "issue", 12))
	}
}
