package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp"
)

type fakeCommit struct {
	tree    string
	parents []string
}

// fakeRepo is acme/app as far as an apply reads and writes it.
type fakeRepo struct {
	mu        sync.Mutex
	labels    map[string]int64
	autoMerge bool
	// noAutoMerge is a plan on which GitHub ignores the setting.
	noAutoMerge bool
	gate        string
	trees       map[string]map[string]string
	commits     map[string]fakeCommit
	refs        map[string]string
	pulls       []string
	// writes records each write as "token METHOD path".
	writes []string
	// fail refuses a write by "METHOD path".
	fail map[string]int
}

func newFakeRepo() *fakeRepo {
	f := &fakeRepo{
		labels: map[string]int64{"bug": 1}, trees: map[string]map[string]string{},
		commits: map[string]fakeCommit{}, refs: map[string]string{}, fail: map[string]int{},
	}
	f.push("main", map[string]string{"README.md": "hi\n", ".github/CODEOWNERS": "* @someone\n"})
	return f
}

func fakeSHA(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:20])
}

func (f *fakeRepo) addTree(files map[string]string) string {
	sha := fakeSHA(files)
	f.trees[sha] = files
	return sha
}

// push commits files to branch.
func (f *fakeRepo) push(branch string, files map[string]string) {
	tree := f.addTree(files)
	var parents []string
	if head := f.refs[branch]; head != "" {
		parents = []string{head}
	}
	sha := fakeSHA([]any{tree, parents, len(f.commits)})
	f.commits[sha] = fakeCommit{tree, parents}
	f.refs[branch] = sha
}

func (f *fakeRepo) files(branch string) map[string]string {
	return f.trees[f.commits[f.refs[branch]].tree]
}

func (f *fakeRepo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	refuse := func(status int) {
		w.WriteHeader(status)
		reply(map[string]string{"message": "refused by the fake"})
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/acme/app")
	if !ok {
		refuse(http.StatusNotFound)
		return
	}
	var in struct {
		Name       string `json:"name"`
		AllowMerge bool   `json:"allow_auto_merge"`
		Properties []struct {
			Value string `json:"value"`
		} `json:"properties"`
		BaseTree string `json:"base_tree"`
		Tree     any    `json:"tree"`
		Parents  []string
		Ref, SHA string
		Force    bool
		Head     string
	}
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" "+r.Method+" "+path)
		if status := f.fail[r.Method+" "+path]; status != 0 {
			refuse(status)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case r.Method == http.MethodGet && path == "":
		reply(map[string]any{"default_branch": "main", "allow_auto_merge": f.autoMerge, "owner": map[string]string{"type": "Organization"}})
	case r.Method == http.MethodPatch && path == "":
		f.autoMerge = in.AllowMerge && !f.noAutoMerge
		reply(map[string]any{"allow_auto_merge": f.autoMerge})
	case r.Method == http.MethodGet && path == "/properties/values":
		out := []map[string]string{}
		if f.gate != "" {
			out = append(out, map[string]string{"property_name": "merge-gate", "value": f.gate})
		}
		reply(out)
	case r.Method == http.MethodPatch && path == "/properties/values":
		f.gate = in.Properties[0].Value
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/labels":
		out := []map[string]any{}
		for _, n := range slices.Sorted(maps.Keys(f.labels)) {
			out = append(out, map[string]any{"name": n, "id": f.labels[n]})
		}
		reply(out)
	case r.Method == http.MethodPost && path == "/labels":
		f.labels[in.Name] = int64(100 + len(f.labels))
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{"name": in.Name, "id": f.labels[in.Name]})
	case r.Method == http.MethodGet && path == "/contents":
		reply([]map[string]string{{"name": "README.md"}})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/contents/"):
		content, ok := f.files("main")[strings.TrimPrefix(path, "/contents/")]
		if !ok {
			refuse(http.StatusNotFound)
			return
		}
		reply(map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/ref/heads/"):
		sha, ok := f.refs[strings.TrimPrefix(path, "/git/ref/heads/")]
		if !ok {
			refuse(http.StatusNotFound)
			return
		}
		reply(map[string]any{"object": map[string]string{"sha": sha}})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/commits/"):
		c := f.commits[strings.TrimPrefix(path, "/git/commits/")]
		reply(map[string]any{"tree": map[string]string{"sha": c.tree}})
	case r.Method == http.MethodPost && path == "/git/trees":
		files := maps.Clone(f.trees[in.BaseTree])
		for _, e := range in.Tree.([]any) {
			m := e.(map[string]any)
			files[m["path"].(string)] = m["content"].(string)
		}
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"sha": f.addTree(files)})
	case r.Method == http.MethodPost && path == "/git/commits":
		c := fakeCommit{in.Tree.(string), in.Parents}
		sha := fakeSHA([]any{c.tree, c.parents, len(f.commits)})
		f.commits[sha] = c
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"sha": sha})
	case r.Method == http.MethodPost && path == "/git/refs":
		f.refs[strings.TrimPrefix(in.Ref, "refs/heads/")] = in.SHA
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/git/refs/heads/"):
		branch := strings.TrimPrefix(path, "/git/refs/heads/")
		if in.Force || !slices.Contains(f.commits[in.SHA].parents, f.refs[branch]) {
			refuse(http.StatusUnprocessableEntity)
			return
		}
		f.refs[branch] = in.SHA
		reply(map[string]string{})
	case r.Method == http.MethodGet && path == "/pulls":
		out := []map[string]string{}
		if r.URL.Query().Get("head") == "acme:chuck-setup" {
			for _, u := range f.pulls {
				out = append(out, map[string]string{"html_url": u})
			}
		}
		reply(out)
	case r.Method == http.MethodPost && path == "/pulls":
		u := fmt.Sprintf("https://github.com/acme/app/pull/%d", len(f.pulls)+1)
		f.pulls = append(f.pulls, u)
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"html_url": u})
	default:
		refuse(http.StatusNotFound)
	}
}

type applyFixture struct {
	*setupFormFixture
	repo *fakeRepo
	n    int
}

func newApplyFixture(t *testing.T) *applyFixture {
	t.Helper()
	pf, _ := newActionsFixture(t)
	f := &applyFixture{setupFormFixture: &setupFormFixture{pagesFixture: pf}, repo: newFakeRepo()}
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
		f.repo.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.auth.Setup = &setupapp.App{ClientID: "setup-cid", ClientSecret: "setup-secret", GitHubURL: f.auth.GitHubURL, APIURL: srv.URL}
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
	before := maps.Clone(f.repo.files("main"))
	plan, id := f.plan()
	wants(t, plan, `action="/repos/acme/app/setup/apply"`, `Apply</button>`,
		"Apply also adds to <span class=\"mono\">.claude/loop.json</span>", "<span class=\"mono\">builder:tinker</span>, ")

	// AC-1: the press only sends the browser to sign in to chuck-setup.
	rec := f.press(id)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || loc.Query().Get("client_id") != "setup-cid" || len(f.repo.writes) != 0 {
		t.Fatalf("press: %d to %q, writes %q", rec.Code, loc, f.repo.writes)
	}
	code, to := f.signIn(rec, humanID)
	body := f.body(to)

	// AC-2: everything the plan showed, written as the person who pressed.
	for _, w := range f.repo.writes {
		if !strings.HasPrefix(w, "user-"+code+" ") {
			t.Errorf("write with another token: %q", w)
		}
	}
	for _, l := range []string{"builder:tinker", "priority:p0", "priority:p3", "loop:ready"} {
		if f.repo.labels[l] == 0 {
			t.Errorf("label %s was not made", l)
		}
	}
	if !f.repo.autoMerge || f.repo.gate != "chuck" || len(f.repo.pulls) != 1 {
		t.Errorf("auto-merge %v, gate %q, pulls %q", f.repo.autoMerge, f.repo.gate, f.repo.pulls)
	}
	if !maps.Equal(f.repo.files("main"), before) {
		t.Error("the default branch changed")
	}
	got := f.repo.files("chuck-setup")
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
		if loop.Labels[l] != f.repo.labels[l] {
			t.Errorf("loop.json pins %s as %d, GitHub's id is %d", l, loop.Labels[l], f.repo.labels[l])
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
	head := f.repo.refs["chuck-setup"]
	_, id = f.plan()
	body, _ = f.apply(id)
	wants(t, body, `href="https://github.com/acme/app/pull/1"`, "The plan was applied.")
	if f.repo.refs["chuck-setup"] != head || len(f.repo.pulls) != 1 {
		t.Errorf("a second apply moved the branch or opened another PR: %q", f.repo.pulls)
	}
}

func TestSetupApplyNeedsThePersonsSignIn(t *testing.T) {
	f := newApplyFixture(t)
	check := func(body string) {
		t.Helper()
		wants(t, body, "Nothing was applied: the repo is unchanged.", "did not sign you in as the person")
		if len(f.repo.writes) != 0 {
			t.Errorf("writes %q", f.repo.writes)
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
	if len(f.repo.writes) != 0 || id == "" {
		t.Errorf("writes %q, plan %q", f.repo.writes, id)
	}
}

func TestSetupApplyOfAChangedRepo(t *testing.T) {
	for name, change := range map[string]func(*fakeRepo){
		"a file":  func(r *fakeRepo) { r.push("main", map[string]string{".github/CODEOWNERS": "* @other\n"}) },
		"a label": func(r *fakeRepo) { r.labels["priority:p1"] = 7 },
		"the gate": func(r *fakeRepo) {
			r.gate = "owner"
		},
		"auto-merge": func(r *fakeRepo) { r.autoMerge = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplyFixture(t)
			_, id := f.plan()
			change(f.repo)
			body, code := f.apply(id)
			wants(t, body, "Nothing was applied: the repo is unchanged.", "Review a new plan.", "Show a new plan",
				`name="builder" value="tinker"`)
			if len(f.repo.writes) != 0 {
				t.Errorf("writes %q", f.repo.writes)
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
			f.repo.fail[tc.fail] = http.StatusForbidden
			_, id := f.plan()
			body, _ := f.apply(id)
			wants(t, body, append(tc.rows, "The apply stopped part way.", "Show a new plan", "doctor, read after the apply")...)

			delete(f.repo.fail, tc.fail)
			_, id = f.plan()
			body, _ = f.apply(id)
			wants(t, body, "The plan was applied.", `href="https://github.com/acme/app/pull/1"`)
			if len(f.repo.pulls) != 1 || !f.repo.autoMerge || f.repo.gate != "chuck" {
				t.Errorf("pulls %q, auto-merge %v, gate %q", f.repo.pulls, f.repo.autoMerge, f.repo.gate)
			}
			loop, err := config.ParseLoop([]byte(f.repo.files("chuck-setup")[".claude/loop.json"]))
			if err != nil || loop.Labels["builder:tinker"] != f.repo.labels["builder:tinker"] {
				t.Errorf("pins %v, %v", loop, err)
			}
		})
	}
}

// A branch left from before is moved forward to the plan's files, keeping
// nothing else it held.
func TestSetupApplyOverAnOldBranch(t *testing.T) {
	f := newApplyFixture(t)
	f.repo.push("chuck-setup", map[string]string{".github/workflows/evil.yml": "on: push\n"})
	old := f.repo.refs["chuck-setup"]
	_, id := f.plan()
	body, _ := f.apply(id)
	wants(t, body, "The plan was applied.")
	if _, ok := f.repo.files("chuck-setup")[".github/workflows/evil.yml"]; ok {
		t.Error("the pull request holds a file the plan did not show")
	}
	if p := f.repo.commits[f.repo.refs["chuck-setup"]].parents; !slices.Equal(p, []string{old, f.repo.refs["main"]}) {
		t.Errorf("parents %q", p)
	}
}

func TestSetupApplyAutoMergeIgnored(t *testing.T) {
	f := newApplyFixture(t)
	f.repo.noAutoMerge = true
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
