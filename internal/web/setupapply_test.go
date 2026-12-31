package web

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repotest"
)

type applyFixture struct {
	*setupFormFixture
	repo *repotest.Repo
	n    int
}

func newApplyFixture(t *testing.T) *applyFixture {
	t.Helper()
	pf, _ := newActionsFixture(t)
	f := &applyFixture{setupFormFixture: &setupFormFixture{pagesFixture: pf}, repo: repotest.New()}
	f.pages.Survey = doctor.SurveyOptions{Chuck: &config.Chuck{CodeOwner: "clark", Builders: []config.Builder{{Name: "tinker"}}}}
	github, err := url.Parse(f.auth.APIURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(github)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" || strings.HasPrefix(r.URL.Path, "/applications/") || strings.HasPrefix(r.URL.Path, "/login/") {
			proxy.ServeHTTP(w, r)
			return
		}
		f.repo.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.auth.Setup = &setupapp.App{ClientID: "setup-cid", ClientSecret: "setup-secret", GitHubURL: srv.URL, APIURL: srv.URL}
	return f
}

var planIDRe = regexp.MustCompile(`name="plan" value="([^"]+)"`)

// plan presses Show plan with the builder tinker and returns the plan page.
func (f *applyFixture) plan() (body, id string) {
	f.t.Helper()
	rec := f.postForm(setupPath, f.fields(map[string]string{"builder": "tinker"}))
	f.signIn(rec, humanID)
	body = f.body(setupPath + "/plan")
	if m := planIDRe.FindStringSubmatch(body); m != nil {
		id = m[1]
	}
	return body, id
}

// signIn finishes the sign-in rec started, as user.
func (f *applyFixture) signIn(rec *httptest.ResponseRecorder, user int64) (code, to string) {
	f.t.Helper()
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
		f.t.Fatalf("press: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	f.n++
	code = fmt.Sprintf("code-%d", f.n)
	f.gh.mu.Lock()
	f.gh.codes[code] = fakeCode{challenge: loc.Query().Get("code_challenge"), userID: user, client: "setup-cid"}
	f.gh.mu.Unlock()
	done := f.callback(loc.Query().Get("state"), code, cookieNamed(rec, setupCookie), f.cookie)
	if done.Code != http.StatusSeeOther {
		f.t.Fatalf("callback: %d\n%s", done.Code, f.log)
	}
	return code, done.Header().Get("Location")
}

func (f *applyFixture) press(id string) *httptest.ResponseRecorder {
	return f.postForm(setupPath+"/apply", f.form("plan", id))
}

// apply presses Apply, signs in and returns the result page.
func (f *applyFixture) apply(id string) (body, code string) {
	f.t.Helper()
	code, to := f.signIn(f.press(id), humanID)
	if to != setupPath+"/result" {
		f.t.Fatalf("callback to %q\n%s", to, f.log)
	}
	return f.body(to), code
}

func TestSetupApply(t *testing.T) {
	f := newApplyFixture(t)
	before := maps.Clone(f.repo.Files("main"))
	plan, id := f.plan()
	wants(t, plan, `action="/repos/acme/app/setup/apply"`, `Apply</button>`,
		"Apply also adds to <span class=\"mono\">.claude/loop.json</span>", "<span class=\"mono\">builder:tinker</span>, ")

	// AC-1: the press only sends the browser to sign in to chuck-setup.
	rec := f.press(id)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || loc.Query().Get("client_id") != "setup-cid" || len(f.repo.Writes) != 0 {
		t.Fatalf("press: %d to %q, writes %q", rec.Code, loc, f.repo.Writes)
	}
	code, to := f.signIn(rec, humanID)
	body := f.body(to)

	// AC-2: everything the plan showed, written as the person who pressed.
	for _, w := range f.repo.Writes {
		if !strings.HasPrefix(w, "user-"+code+" ") {
			t.Errorf("write with another token: %q", w)
		}
	}
	for _, l := range []string{"builder:tinker", "priority:p0", "priority:p3", "loop:ready"} {
		if f.repo.Labels[l] == 0 {
			t.Errorf("label %s was not made", l)
		}
	}
	if !f.repo.AutoMerge || f.repo.Gate != "chuck" || len(f.repo.Pulls) != 1 {
		t.Errorf("auto-merge %v, gate %q, pulls %q", f.repo.AutoMerge, f.repo.Gate, f.repo.Pulls)
	}
	if !maps.Equal(f.repo.Files("main"), before) {
		t.Error("the default branch changed")
	}
	got := f.repo.Files("chuck-setup")
	var changed []string
	for p, c := range got {
		if before[p] != c {
			changed = append(changed, p)
		}
	}
	slices.Sort(changed)
	_, skills, err := preset.Skills()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".claude/loop.json", ".claude/project-profile.md", ".github/CODEOWNERS", ".github/workflows/ci.yml", "AGENTS.md", "CLAUDE.md"}
	for _, s := range skills {
		want = append(want, s.Path)
		if got[s.Path] != string(s.Data) {
			t.Errorf("%s is not as chuck vendors it", s.Path)
		}
	}
	slices.Sort(want)
	if !slices.Equal(changed, want) {
		t.Errorf("changed %q", changed)
	}
	// The page names the skill files without showing them.
	wants(t, plan, "<h3>Vendored skills</h3>", `<li><span class="mono">.claude/skills/pr-review/SKILL.md</span> (new file)</li>`)
	if strings.Contains(plan, `<h3><span class="mono">.claude/skills/pr-review/`) {
		t.Error("the plan page shows a skill file")
	}
	loop, err := config.ParseLoop([]byte(got[".claude/loop.json"]))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"builder:tinker", "priority:p0", "priority:p3"} {
		if loop.Labels[l] != f.repo.Labels[l] {
			t.Errorf("loop.json pins %s as %d, GitHub's id is %d", l, loop.Labels[l], f.repo.Labels[l])
		}
	}

	// AC-3: the pull request and doctor's table, read after the apply.
	wants(t, body, `href="https://github.com/acme/app/pull/1"`, "The plan was applied.", "Make 24 labels",
		"Set merge-gate to chuck", "doctor, read after the apply", "<th>Check</th>")
	check, err := f.store.RepoCheck(context.Background(), humanID, "acme", "app")
	if err != nil || check.MergeGate != "chuck" {
		t.Errorf("saved %+v, %v", check, err)
	}
	if strings.Contains(body, "was not revoked") || strings.Contains(body, "did not confirm") {
		t.Error("says the token was not revoked")
	}
	if !slices.Contains(f.gh.revoked, "user-"+code) {
		t.Errorf("revoked %q", f.gh.revoked)
	}
	// The plan is spent.
	if rec := f.get(setupPath + "/plan"); rec.Header().Get("Location") != setupPath+"/result" {
		t.Errorf("plan page after the apply: %d", rec.Code)
	}

	// Applying again changes only what differs, and opens no second PR.
	head := f.repo.Refs["chuck-setup"]
	_, id = f.plan()
	body, _ = f.apply(id)
	wants(t, body, `href="https://github.com/acme/app/pull/1"`, "The plan was applied.")
	if f.repo.Refs["chuck-setup"] != head || len(f.repo.Pulls) != 1 {
		t.Errorf("a second apply moved the branch or opened another PR: %q", f.repo.Pulls)
	}
}

func TestSetupApplyNeedsThePersonsSignIn(t *testing.T) {
	f := newApplyFixture(t)
	check := func(body string) {
		t.Helper()
		wants(t, body, "Nothing was applied: the repo is unchanged.", "did not sign you in as the person")
		if len(f.repo.Writes) != 0 {
			t.Errorf("writes %q", f.repo.Writes)
		}
	}
	// Cancelled at GitHub.
	_, id := f.plan()
	rec := f.press(id)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := url.Values{"state": {loc.Query().Get("state")}, "error": {"access_denied"}}
	done := f.do(httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil), cookieNamed(rec, setupCookie), f.cookie)
	if done.Header().Get("Location") != setupPath+"/result" {
		t.Fatalf("cancelled: %d %s", done.Code, done.Body)
	}
	check(f.body(setupPath + "/result"))

	// Finished as someone else.
	_, id = f.plan()
	_, to := f.signIn(f.press(id), humanID+1)
	check(f.body(to))
}

func TestSetupApplyRefusesThePost(t *testing.T) {
	f := newApplyFixture(t)
	_, id := f.plan()
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"no session": f.post(setupPath+"/apply", f.csrf(f.cookie)),
		"no csrf":    f.post(setupPath+"/apply", "", f.cookie),
		"wrong csrf": f.post(setupPath+"/apply", "wrong", f.cookie),
	} {
		if rec.Code == http.StatusOK || cookieNamed(rec, setupCookie) != nil || strings.Contains(rec.Header().Get("Location"), "authorize") {
			t.Errorf("%s: %d to %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	// A page showing an older plan than the one held does not run it.
	if rec := f.press("older"); rec.Header().Get("Location") != setupPath+"/plan?newer=1" {
		t.Errorf("old plan: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	wants(t, f.body(setupPath+"/plan?newer=1"), "a newer plan replaced the one you pressed Apply on")
	if len(f.repo.Writes) != 0 || id == "" {
		t.Errorf("writes %q, plan %q", f.repo.Writes, id)
	}
}

func TestSetupApplyOfAChangedRepo(t *testing.T) {
	for name, change := range map[string]func(*repotest.Repo){
		"a file":  func(r *repotest.Repo) { r.Push("main", map[string]string{".github/CODEOWNERS": "* @other\n"}) },
		"a label": func(r *repotest.Repo) { r.Labels["priority:p1"] = 7 },
		"the gate": func(r *repotest.Repo) {
			r.Gate = "owner"
		},
		"auto-merge": func(r *repotest.Repo) { r.AutoMerge = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplyFixture(t)
			_, id := f.plan()
			change(f.repo)
			body, code := f.apply(id)
			wants(t, body, "Nothing was applied: the repo is unchanged.", "Review a new plan.", "Show a new plan",
				`name="builder" value="tinker"`)
			if len(f.repo.Writes) != 0 {
				t.Errorf("writes %q", f.repo.Writes)
			}
			if !slices.Contains(f.gh.revoked, "user-"+code) {
				t.Error("not revoked")
			}
		})
	}
}

func TestSetupApplyStoppedPartWay(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		rows       []string
	}{
		{"labels", "POST /labels", []string{"0 of 24 made, then builder:tinker", "not run"}},
		{"gate", "PATCH /properties/values", []string{`<td>Set merge-gate to chuck</td><td class="mono">failed</td>`,
			`<td>Turn on Allow auto-merge</td><td class="mono">done</td>`,
			`<td>Open the setup pull request</td><td class="mono">not run</td>`}},
		{"the branch", "POST /git/refs", []string{`<td>Open the setup pull request</td><td class="mono">failed</td>`}},
		{"the pull request", "POST /pulls", []string{`<td>Make 24 labels</td><td class="mono">done</td>`,
			`<td>Open the setup pull request</td><td class="mono">failed</td>`, "refused by the fake"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newApplyFixture(t)
			f.repo.Fail[tc.fail] = http.StatusForbidden
			_, id := f.plan()
			body, _ := f.apply(id)
			wants(t, body, append(tc.rows, "The apply stopped part way.", "Show a new plan", "doctor, read after the apply")...)

			delete(f.repo.Fail, tc.fail)
			_, id = f.plan()
			body, _ = f.apply(id)
			wants(t, body, "The plan was applied.", `href="https://github.com/acme/app/pull/1"`)
			if len(f.repo.Pulls) != 1 || !f.repo.AutoMerge || f.repo.Gate != "chuck" {
				t.Errorf("pulls %q, auto-merge %v, gate %q", f.repo.Pulls, f.repo.AutoMerge, f.repo.Gate)
			}
			loop, err := config.ParseLoop([]byte(f.repo.Files("chuck-setup")[".claude/loop.json"]))
			if err != nil || loop.Labels["builder:tinker"] != f.repo.Labels["builder:tinker"] {
				t.Errorf("pins %v, %v", loop, err)
			}
		})
	}
}

// A branch left from before is moved forward to the plan's files, keeping
// nothing else it held.
func TestSetupApplyOverAnOldBranch(t *testing.T) {
	f := newApplyFixture(t)
	f.repo.Push("chuck-setup", map[string]string{".github/workflows/evil.yml": "on: push\n"})
	old := f.repo.Refs["chuck-setup"]
	_, id := f.plan()
	body, _ := f.apply(id)
	wants(t, body, "The plan was applied.")
	if _, ok := f.repo.Files("chuck-setup")[".github/workflows/evil.yml"]; ok {
		t.Error("the pull request holds a file the plan did not show")
	}
	if p := f.repo.Commits[f.repo.Refs["chuck-setup"]].Parents; !slices.Equal(p, []string{old, f.repo.Refs["main"]}) {
		t.Errorf("parents %q", p)
	}
}

func TestSetupApplyAutoMergeIgnored(t *testing.T) {
	f := newApplyFixture(t)
	f.repo.NoAutoMerge = true
	_, id := f.plan()
	body, _ := f.apply(id)
	wants(t, body, "this repo cannot use auto-merge", "The apply stopped part way.")
}

func TestSetupApplyNotRevoked(t *testing.T) {
	f := newApplyFixture(t)
	_, id := f.plan()
	// Revoking as a client GitHub does not know is refused.
	real := f.auth.Setup.APIURL
	target, _ := url.Parse(real)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	f.auth.Setup.APIURL = srv.URL
	body, _ := f.apply(id)
	wants(t, body, "GitHub did not confirm that the sign-in token was revoked",
		`href="https://github.com/settings/apps/authorizations"`, "press Revoke beside chuck-setup", "The plan was applied.")
}
