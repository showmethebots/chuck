package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

// setupAPI is GitHub as the chuck-setup sign-in reads it: one installation
// with two repos, one with a CODEOWNERS. Every other read is a 404.
type setupAPI struct {
	mu sync.Mutex
	// fail answers a path holding the key with the status.
	fail  map[string]int
	msg   string
	reads int
}

func (s *setupAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	for part, status := range s.fail {
		if strings.Contains(r.URL.Path, part) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": s.msg})
			return
		}
	}
	org := map[string]string{"login": "acme", "type": "Organization"}
	var out any
	switch p := r.URL.Path; {
	case p == "/user/installations":
		out = map[string]any{"installations": []any{map[string]any{"id": 7}, map[string]any{"id": 8, "suspended_at": "2026-01-01T00:00:00Z"}}}
	case p == "/user/installations/7/repositories":
		out = map[string]any{"repositories": []any{
			map[string]any{"name": "app", "owner": org},
			map[string]any{"name": "<b>new</b>", "owner": org},
		}}
	case p == "/repos/acme/app" || p == "/repos/acme/<b>new</b>":
		out = map[string]any{"default_branch": "main", "owner": org}
	case p == "/repos/acme/app/contents/.github/CODEOWNERS":
		out = map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("* @acme/platform\n"))}
	case p == "/repos/acme/app/properties/values":
		out = []any{map[string]any{"property_name": "merge-gate", "value": "chuck"}}
	case strings.HasSuffix(p, "/properties/values"):
		out = []any{}
	default:
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

type refreshFixture struct {
	*pagesFixture
	api *setupAPI
}

func newRefreshFixture(t *testing.T) *refreshFixture {
	t.Helper()
	f := &refreshFixture{pagesFixture: newPagesFixture(t), api: &setupAPI{}}
	return f
}

// read runs one refresh against the fake, as the signed-in person.
func (f *refreshFixture) read() error {
	f.t.Helper()
	srv := httptest.NewServer(f.api)
	defer srv.Close()
	app := &setupapp.App{ClientID: "id", ClientSecret: "secret", APIURL: srv.URL}
	var readErr error
	// The revoke is a 404 on the fake, which does not matter here.
	_ = app.Apply(context.Background(), "token", func(ctx context.Context, c *setupapp.Client) error {
		readErr = f.pages.readRepos(ctx, repoadd.Reader(c), humanID, doctor.SurveyOptions{CodeOwner: "clark"})
		return readErr
	})
	return readErr
}

func (f *refreshFixture) body(path string) string {
	f.t.Helper()
	rec := f.get(path)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// row is the /repos table row holding name.
func (f *refreshFixture) row(name string) string {
	f.t.Helper()
	for _, row := range strings.Split(f.body("/repos"), "<tr") {
		if strings.Contains(row, name) {
			return row
		}
	}
	f.t.Fatalf("no row for %s", name)
	return ""
}

func TestReposBeforeAnyRefresh(t *testing.T) {
	f := newRefreshFixture(t)
	if _, err := f.store.UpsertRepo(context.Background(), memory.Repo{Owner: "acme", Name: "app", InstallationID: 7, AppOwner: "acme"}); err != nil {
		t.Fatal(err)
	}
	if row := f.row("acme/app"); !strings.Contains(row, "not checked yet") || strings.Contains(row, ">pass<") {
		t.Errorf("row %s", row)
	}
	body := f.body("/repos")
	if !strings.Contains(body, "Setup is not configured") || strings.Contains(body, "/repos/refresh") {
		t.Error("an unconfigured setup offers Refresh or does not say so")
	}
}

func TestRefreshListsEveryRepoTheAppSees(t *testing.T) {
	f := newRefreshFixture(t)
	if err := f.read(); err != nil {
		t.Fatal(err)
	}
	row := f.row("acme/app")
	for _, want := range []string{"not in chuck", ">chuck<", ">none<", `href="/repos/acme/app/doctor">miss</a>`, "read just now"} {
		if !strings.Contains(row, want) {
			t.Errorf("row lacks %q: %s", want, row)
		}
	}
	body := f.body("/repos")
	if strings.Contains(body, "<b>new</b>") || !strings.Contains(body, "acme/&lt;b&gt;new") || !strings.Contains(body, "not set") {
		t.Errorf("GitHub's text is not shown as text: %s", body)
	}
	detail := f.body("/repos/acme/app/doctor")
	for _, want := range []string{"loop.json", "not found on main", doctor.FixWriter, "secrets"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail lacks %q: %s", want, detail)
		}
	}
	// Loading a page reads nothing.
	reads := f.api.reads
	f.body("/repos")
	f.body("/repos/acme/app/doctor")
	if f.api.reads != reads {
		t.Error("a page load read GitHub")
	}
}

func TestRefreshThatCannotReadShowsNoResult(t *testing.T) {
	for name, fail := range map[string]struct {
		path   string
		status int
		msg    string
	}{
		"one repo's read":     {"/repos/acme/app/rulesets", 502, ""},
		"a rate limit as 403": {"/repos/acme/app/rulesets", 403, "API rate limit exceeded"},
		"the repo itself":     {"/repos/acme/app", 403, ""},
		"loop.json":           {"/repos/acme/app/contents/.claude/loop.json", 403, ""},
		"the properties":      {"/repos/acme/app/properties", 403, ""},
		"the installations":   {"/user/installations", 500, ""},
		"one installation":    {"/user/installations/7/repositories", 500, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefreshFixture(t)
			// An earlier pass must not outlive a refresh that could not read it.
			seed := []memory.RepoCheck{{Owner: "acme", Name: "app", Result: doctor.Pass, Report: `{"rows":[]}`}}
			if err := f.store.SaveRepoChecks(context.Background(), humanID, seed, true, time.Now()); err != nil {
				t.Fatal(err)
			}
			f.api.fail, f.api.msg = map[string]int{fail.path: fail.status}, fail.msg
			if err := f.read(); !errors.Is(err, errRefreshUnfinished) {
				t.Fatalf("err %v", err)
			}
			if row := f.row("acme/app"); !strings.Contains(row, "could not be read") || strings.Contains(row, "/doctor") {
				t.Errorf("row %s", row)
			}
			if rec := f.get("/repos/acme/app/doctor"); rec.Code != http.StatusNotFound {
				t.Errorf("detail of an unread repo: %d", rec.Code)
			}
		})
	}
}

func TestFinishedRefreshDropsAReposNoLongerSeen(t *testing.T) {
	f := newRefreshFixture(t)
	ctx := context.Background()
	gone := []memory.RepoCheck{{Owner: "acme", Name: "gone", Result: doctor.Pass, Report: `{"rows":[]}`}}
	other := []memory.RepoCheck{{Owner: "acme", Name: "private-to-another", Result: doctor.Pass, Report: `{"rows":[]}`}}
	for user, checks := range map[int64][]memory.RepoCheck{humanID: gone, humanID + 1: other} {
		if err := f.store.SaveRepoChecks(ctx, user, checks, true, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.read(); err != nil {
		t.Fatal(err)
	}
	body := f.body("/repos")
	if strings.Contains(body, "acme/gone") || strings.Contains(body, "private-to-another") {
		t.Errorf("shows a repo the person no longer sees, or another person's: %s", body)
	}
	if rec := f.get("/repos/acme/private-to-another/doctor"); rec.Code != http.StatusNotFound {
		t.Errorf("another person's report: %d", rec.Code)
	}
}

// The button's whole trip: press, sign in (or cancel) at GitHub, come back.
func TestRefreshButton(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.pages.Survey.Chuck = &config.Chuck{CodeOwner: "acme/platform"}
	api := &setupAPI{}
	github, err := url.Parse(f.auth.APIURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(github)
	var down atomic.Bool // GitHub fails who signed in, and the revoke
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Who signed in, and the revoke, are the fake sign-in's.
		if r.URL.Path == "/user" || strings.HasPrefix(r.URL.Path, "/applications/") {
			if down.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			proxy.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	f.auth.Setup = &setupapp.App{ClientID: "setup-cid", ClientSecret: "setup-secret", GitHubURL: f.auth.GitHubURL, APIURL: srv.URL}

	if !strings.Contains(f.get("/repos").Body.String(), `action="/repos/refresh"`) {
		t.Fatal("no Refresh button")
	}
	press := func(code string) (*http.Cookie, string) {
		t.Helper()
		rec := f.postForm("/repos/refresh", f.form())
		loc, err := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
			t.Fatalf("press: %d %s", rec.Code, rec.Body)
		}
		f.gh.mu.Lock()
		f.gh.codes[code] = fakeCode{challenge: loc.Query().Get("code_challenge"), userID: humanID, client: "setup-cid"}
		f.gh.mu.Unlock()
		return cookieNamed(rec, setupCookie), loc.Query().Get("state")
	}

	sc, state := press("cancelled")
	q := url.Values{"state": {state}, "error": {"access_denied"}}
	rec := f.do(httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil), sc, f.cookie)
	if to := rec.Header().Get("Location"); to != "/repos?refresh=failed" || api.reads != 0 {
		t.Fatalf("cancel: %d to %q after %d reads", rec.Code, to, api.reads)
	}
	if !strings.Contains(f.get("/repos?refresh=failed").Body.String(), "The refresh did not finish") {
		t.Error("no message")
	}

	// The read never starts and the token is not revoked: both are said.
	down.Store(true)
	sc, state = press("code-down")
	rec = f.callback(state, "code-down", sc, f.cookie)
	if to := rec.Header().Get("Location"); to != "/repos?refresh=failed&revoke=failed" || api.reads != 0 {
		t.Fatalf("GitHub down: %d to %q after %d reads\n%s", rec.Code, to, api.reads, f.log)
	}
	down.Store(false)

	sc, state = press("code-r")
	rec = f.callback(state, "code-r", sc, f.cookie)
	if to := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || to != "/repos" {
		t.Fatalf("callback: %d to %q\n%s", rec.Code, to, f.log)
	}
	if body := f.get("/repos").Body.String(); !strings.Contains(body, `href="/repos/acme/app/doctor"`) {
		t.Errorf("no result after Refresh: %s", body)
	}
	// Doctor held it to the config's code_owner, not to who pressed.
	wants(t, f.get("/repos/acme/app/doctor").Body.String(), "each naming @acme/platform")
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	if !slices.Equal(f.gh.revoked, []string{"user-code-r"}) {
		t.Errorf("revoked %q", f.gh.revoked)
	}
}

func TestRefreshedSaysHowItWent(t *testing.T) {
	for _, c := range []struct {
		read bool
		err  error
		want string
	}{
		{true, nil, "/repos"},
		{false, errSetupSignIn, "/repos?refresh=failed"},
		{true, setupapp.ErrNotRevoked, "/repos?revoke=failed"},
		{false, errors.Join(errRefreshUnfinished, setupapp.ErrNotRevoked), "/repos?refresh=failed&revoke=failed"},
		{false, errors.Join(setupapp.ErrWrongPerson, setupapp.ErrNotRevoked), "/repos?refresh=failed&revoke=failed"},
	} {
		rec := httptest.NewRecorder()
		refreshed(rec, httptest.NewRequest(http.MethodGet, "/oauth/callback", nil), c.read, c.err)
		if got := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || got != c.want {
			t.Errorf("%v: %d %q, want %q", c.err, rec.Code, got, c.want)
		}
	}
}
