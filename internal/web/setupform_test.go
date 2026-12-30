package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repoadd"
)

type setupFormFixture struct {
	*pagesFixture
	// reads and writes count what reached the fake repo.
	reads, writes int
	broken        bool
	// userOwned makes the repo a person's, which gets no plan.
	userOwned bool
}

func newSetupFormFixture(t *testing.T) *setupFormFixture {
	t.Helper()
	pf, _ := newActionsFixture(t)
	f := &setupFormFixture{pagesFixture: pf}
	f.pages.Survey = doctor.SurveyOptions{Chuck: &config.Chuck{CodeOwner: "clark", Builders: []config.Builder{{Name: "tinker"}}}}
	github, err := url.Parse(f.auth.APIURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(github)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" || strings.HasPrefix(r.URL.Path, "/applications/") {
			proxy.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet {
			f.writes++
		}
		f.reads++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case f.broken:
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/repos/acme/app" && f.userOwned:
			_, _ = w.Write([]byte(`{"default_branch":"main","allow_auto_merge":false,"owner":{"type":"User"}}`))
		case r.URL.Path == "/repos/acme/app":
			_, _ = w.Write([]byte(`{"default_branch":"main","allow_auto_merge":false,"owner":{"type":"Organization"}}`))
		case r.URL.Path == "/repos/acme/app/commits":
			_, _ = w.Write([]byte(`[{"sha":"c0"}]`))
		case r.URL.Path == "/repos/acme/app/properties/values", r.URL.Path == "/repos/acme/app/labels":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/repos/acme/app/contents/.github/CODEOWNERS":
			// "* @<script>"
			_, _ = w.Write([]byte(`{"type":"file","encoding":"base64","content":"KiBAPHNjcmlwdD4K"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	f.auth.Setup = &setupapp.App{ClientID: "setup-cid", ClientSecret: "setup-secret", GitHubURL: f.auth.GitHubURL, APIURL: srv.URL}
	return f
}

const setupPath = "/repos/acme/app/setup"

func (f *setupFormFixture) fields(over map[string]string) url.Values {
	v := f.form("stack", "", "test", "", "builder", "", "gate", "chuck", "risk", "",
		"model_intake", "claude-opus-5-6", "model", "claude-sonnet-5-6", "wip", "1", "stale", "12")
	for k, x := range over {
		v.Set(k, x)
	}
	return v
}

func (f *setupFormFixture) body(path string) string {
	f.t.Helper()
	rec := f.get(path)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// show presses Show plan and finishes the sign-in as user.
func (f *setupFormFixture) show(code string, user int64) string {
	f.t.Helper()
	rec := f.postForm(setupPath, f.fields(nil))
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
		f.t.Fatalf("press: %d %s", rec.Code, rec.Body)
	}
	f.gh.mu.Lock()
	f.gh.codes[code] = fakeCode{challenge: loc.Query().Get("code_challenge"), userID: user, client: "setup-cid"}
	f.gh.mu.Unlock()
	if f.reads != 0 {
		f.t.Fatal("read before the sign-in")
	}
	done := f.callback(loc.Query().Get("state"), code, cookieNamed(rec, setupCookie), f.cookie)
	to := done.Header().Get("Location")
	if done.Code != http.StatusSeeOther || to != setupPath+"/plan" {
		f.t.Fatalf("callback: %d to %q\n%s", done.Code, to, f.log)
	}
	return f.body(to)
}

func wants(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("page lacks %q:\n%s", w, body)
		}
	}
}

func TestSetupFormDefaults(t *testing.T) {
	f := newSetupFormFixture(t)
	wants(t, f.body(setupPath), "Set up acme/app",
		`<option value="" selected>guess from`, `name="test" value=""`, `<option value="" selected>none`,
		`<option value="chuck" selected>`, `rows="3" autocapitalize="off" spellcheck="false"></textarea>`,
		`name="deploy" value="on">`, `name="model_intake" value="claude-opus-5-6"`,
		`name="model" value="claude-sonnet-5-6"`, `name="wip" inputmode="numeric" value="1"`,
		`name="stale" inputmode="numeric" value="12"`, "Show plan")
	if f.reads != 0 {
		t.Error("the form read GitHub")
	}
}

func TestSetupFormPrefillsTheStackAndLinksFromRepos(t *testing.T) {
	f := newSetupFormFixture(t)
	check := memory.RepoCheck{Owner: "acme", Name: "app", Result: "miss", Stack: "node", MergeGate: "owner", LoopState: doctor.LoopMissing}
	done := memory.RepoCheck{Owner: "acme", Name: "done", Result: "pass", MergeGate: "chuck", LoopState: doctor.LoopParsed}
	if err := f.store.SaveRepoChecks(context.Background(), humanID, []memory.RepoCheck{check, done}, true, f.clock()); err != nil {
		t.Fatal(err)
	}
	// Without a loop.json the org's default gate is not a choice.
	wants(t, f.body(setupPath), `<option value="node" selected>`, `name="test" value="npm run ci"`, `<option value="chuck" selected>`)
	repos := f.body("/repos")
	wants(t, repos, `href="/repos/acme/app/setup">Set up</a>`)
	if strings.Contains(repos, "/repos/acme/done/setup") {
		t.Error("a repo that is set up is offered Set up")
	}
}

func TestSetupFormShowsEveryInvalidFieldAndKeepsTheRest(t *testing.T) {
	f := newSetupFormFixture(t)
	rec := f.postForm(setupPath, f.fields(map[string]string{
		"wip": "0", "stale": "soon", "model": "gpt", "risk": "secrets/**", "gate": "owner",
		"stack": "go", "prefilled_stack": "node", "test": "npm run ci",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	wants(t, body, "Use a whole number, at least 1.", "Use a whole number of hours", "Use a Claude model id",
		`value="soon"`, `value="gpt"`, ">secrets/**</textarea>", `<option value="owner" selected>`,
		// The command moved with the stack.
		`name="test" value="go test ./..."`)
	if cookieNamed(rec, setupCookie) != nil || f.reads != 0 {
		t.Error("an invalid form started a sign-in")
	}
}

func TestSetupPlan(t *testing.T) {
	f := newSetupFormFixture(t)
	body := f.show("code-p", humanID)
	wants(t, body, ".github/workflows/ci.yml</span> (new file)", ".claude/loop.json</span> (new file)",
		".github/CODEOWNERS</span> (changed)", "- * @&lt;script&gt;", "&#43; /.claude/** @clark",
		"priority:p0", "loop:ready", ">not set</span> → <span class=\"mono\">chuck<", "will be turned on", "Set up chuck")
	if strings.Contains(body, "<script>") {
		t.Error("a file's content reached the page as markup")
	}
	if f.writes != 0 {
		t.Errorf("%d writes", f.writes)
	}
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	if !slices.Equal(f.gh.revoked, []string{"user-code-p"}) {
		t.Errorf("revoked %q", f.gh.revoked)
	}
}

func TestSetupPlanRefused(t *testing.T) {
	f := newSetupFormFixture(t)
	body := f.show("code-x", humanID+1)
	wants(t, body, "did not sign you in as the person", "There is no plan.")
	if f.reads != 0 {
		t.Error("another person's sign-in read the repo")
	}
	f.broken = true
	rec := f.postForm(setupPath, f.fields(nil))
	loc, _ := url.Parse(rec.Header().Get("Location"))
	// A press drops the plan before it, so a sign-in left unfinished shows
	// none.
	if to := f.get(setupPath + "/plan"); to.Code != http.StatusSeeOther {
		t.Errorf("plan page after an unfinished press: %d", to.Code)
	}
	f.gh.mu.Lock()
	f.gh.codes["code-b"] = fakeCode{challenge: loc.Query().Get("code_challenge"), userID: humanID, client: "setup-cid"}
	f.gh.mu.Unlock()
	f.callback(loc.Query().Get("state"), "code-b", cookieNamed(rec, setupCookie), f.cookie)
	body = f.body(setupPath + "/plan")
	wants(t, body, "GitHub could not be read", "HTTP 502", "There is no plan.")
	if strings.Contains(body, "ci.yml") {
		t.Error("a partial plan")
	}

	if rec := f.post(setupPath, "wrong", f.cookie); rec.Code != http.StatusForbidden {
		t.Errorf("bad csrf: %d", rec.Code)
	}
	if rec := f.get("/repos/acme/bad%20name/setup"); rec.Code != http.StatusNotFound {
		t.Errorf("bad repo name: %d", rec.Code)
	}
}

func TestSetupPlanSaysWhyARepoGetsNone(t *testing.T) {
	f := newSetupFormFixture(t)
	f.userOwned = true
	body := f.show("code-p", humanID)
	wants(t, body, "chuck cannot plan this repo: only an organization&#39;s repo has a merge-gate property to set.", "There is no plan.")
	if strings.Contains(body, "could not be read") {
		t.Error("GitHub answered, but the page says it could not be read")
	}
}

func TestLineDiff(t *testing.T) {
	show := func(old, new string) string {
		var out []string
		for _, l := range lineDiff(old, new) {
			out = append(out, l.Op+l.Text)
		}
		return strings.Join(out, "|")
	}
	for _, tc := range []struct{ old, new, want string }{
		{"", "a\nb\n", "+a|+b"},
		{"a\nb\nc\n", "a\nx\nc\n", " a|-b|+x| c"},
		{"a\n", "a", `-a|+a|\No newline at end of file`},
		{"a\nb\n", "b\n", "-a| b"},
	} {
		if got := show(tc.old, tc.new); got != tc.want {
			t.Errorf("%q to %q: %q, want %q", tc.old, tc.new, got, tc.want)
		}
	}
}

// A refresh saves the stack it guessed, which is what prefills the form.
func TestRefreshSavesTheStack(t *testing.T) {
	f := newRefreshFixture(t)
	api := f.api
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/contents" {
			_, _ = w.Write([]byte(`[{"name":"go.mod"}]`))
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	app := &setupapp.App{ClientID: "id", ClientSecret: "secret", APIURL: srv.URL}
	_ = app.Apply(context.Background(), "token", func(ctx context.Context, c *setupapp.Client) error {
		return f.pages.readRepos(ctx, repoadd.Reader(c), humanID, doctor.SurveyOptions{CodeOwner: "clark"})
	})
	got, err := f.store.RepoCheck(context.Background(), humanID, "acme", "app")
	if err != nil || got.Stack != "go" {
		t.Errorf("stack %q, %v", got.Stack, err)
	}
}
