package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp/repotest"
)

const createAt = "/repos/acme/app/create"

// newCreateFixture is a GitHub whose org acme has no repo app yet.
func newCreateFixture(t *testing.T) *applyFixture {
	t.Helper()
	f := newApplyFixture(t)
	f.repo = repotest.Empty()
	f.repo.Missing, f.repo.GitDir = true, t.TempDir()
	f.pages.Survey.Chuck.Apps = []config.App{{Owner: "acme"}}
	return f
}

func (f *applyFixture) createFields(over map[string]string) url.Values {
	v := f.fields(map[string]string{"owner": "acme", "name": "app", "visibility": "private", "stack": "go", "builder": "tinker"})
	for k, x := range over {
		v.Set(k, x)
	}
	return v
}

// createPlan presses Show plan on the Create form and returns the plan page.
func (f *applyFixture) createPlan(over map[string]string) (body, id string) {
	f.t.Helper()
	_, to := f.signIn(f.postForm("/repos/new", f.createFields(over)), humanID)
	if to != createAt+"/plan" {
		f.t.Fatalf("callback to %q\n%s", to, f.log)
	}
	body = f.body(to)
	if m := planIDRe.FindStringSubmatch(body); m != nil {
		id = m[1]
	}
	return body, id
}

func (f *applyFixture) pressCreate(id string) *httptest.ResponseRecorder {
	return f.postForm(createAt+"/apply", f.form("plan", id))
}

// create presses Create, signs in and returns the result page.
func (f *applyFixture) create(id string) (body, code string) {
	f.t.Helper()
	code, to := f.signIn(f.pressCreate(id), humanID)
	if to != createAt+"/result" {
		f.t.Fatalf("callback to %q\n%s", to, f.log)
	}
	return f.body(to), code
}

func lacks(t *testing.T, body string, not ...string) {
	t.Helper()
	for _, n := range not {
		if strings.Contains(body, n) {
			t.Errorf("page has %q:\n%s", n, body)
		}
	}
}

const repoLink = `<a href="https://github.com/acme/app">`

// AC-1: the form, linked from /repos, with Set up's settings and defaults.
func TestCreateForm(t *testing.T) {
	f := newCreateFixture(t)
	wants(t, f.body("/repos"), `<a href="/repos/new">Create a repo</a>`)
	form, setup := f.body("/repos/new"), f.body(setupPath)
	wants(t, form, `name="owner" value="acme"`, `name="name" value=""`,
		`<option value="private" selected>private</option>`, `<option value="public">public</option>`,
		`<option value="" selected>choose one</option>`, "Show plan")
	fields := func(page string) string {
		_, page, ok := strings.Cut(page, "<label>Stack")
		if !ok {
			t.Fatalf("no settings:\n%s", page)
		}
		page, _, _ = strings.Cut(page, "Show plan")
		return page
	}
	if got, want := fields(form), strings.Replace(fields(setup), "guess from the repo&#39;s files", "choose one", 1); got != strings.Replace(want, "guess from the repo's files", "choose one", 1) {
		t.Errorf("the Create form's settings differ from Set up's:\n%s\n---\n%s", got, want)
	}

	f.auth.Setup = nil
	lacks(t, f.body("/repos"), `href="/repos/new"`)
	wants(t, f.body("/repos/new"), "Setup is not configured")
	if rec := f.postForm("/repos/new", f.createFields(nil)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Setup is not configured") {
		t.Errorf("post with no setup App: %d", rec.Code)
	}
}

// AC-2, AC-3 and AC-4.
func TestCreate(t *testing.T) {
	for _, tc := range []struct{ visibility, gate string }{{"private", "chuck"}, {"public", "owner"}} {
		t.Run(tc.visibility, func(t *testing.T) {
			f := newCreateFixture(t)
			// Not whoever presses, and doctor holds the repo to it all the same.
			f.pages.Survey.Chuck.CodeOwner = "acme/platform"
			plan, id := f.createPlan(map[string]string{"visibility": tc.visibility, "gate": tc.gate})
			files := []string{".claude/loop.json", ".claude/project-profile.md", ".claude/skills.json", ".github/CODEOWNERS", ".github/workflows/ci.yml", "AGENTS.md", "CLAUDE.md"}
			_, skills, err := preset.Skills()
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range skills {
				if !slices.Contains(files, s.Path) {
					files = append(files, s.Path)
				}
			}
			for _, p := range files {
				wants(t, plan, `<span class="mono">`+p+"</span> (new file)")
			}
			wants(t, plan, `To create: <span class="mono">acme/app</span>, <strong>`+tc.visibility+"</strong>",
				`<li class="mono">builder:tinker</li>`, `<li class="mono">loop:ready</li>`,
				`<dt>merge-gate</dt><dd><span class="mono">`+tc.gate+"</span>", "Create also adds to", ">Create</button>")
			if len(f.repo.Writes) != 0 || !f.repo.Missing {
				t.Fatalf("the plan wrote %q", f.repo.Writes)
			}

			// The press only sends the browser to sign in to chuck-setup.
			rec := f.pressCreate(id)
			loc, _ := url.Parse(rec.Header().Get("Location"))
			if loc.Query().Get("client_id") != "setup-cid" || len(f.repo.Writes) != 0 {
				t.Fatalf("press: to %q, writes %q", loc, f.repo.Writes)
			}
			code, to := f.signIn(rec, humanID)
			body := f.body(to)
			wants(t, body, "The repo was created as planned.", repoLink, "<td>Create the repo, "+tc.visibility+"</td>",
				"doctor, read after the apply", "<th>Check</th>", "each naming @acme/platform</td>")
			lacks(t, body, "<form class=\"act\" method=\"post\" action=\"/repos", "was not revoked", "did not confirm")

			for _, w := range f.repo.Writes {
				if !strings.HasPrefix(w, "user-"+code+" ") {
					t.Errorf("write with another token: %q", w)
				}
			}
			if f.repo.Missing || f.repo.Visibility != tc.visibility || f.repo.Gate != tc.gate || !f.repo.AutoMerge || len(f.repo.Pulls) != 0 {
				t.Errorf("made %+v", f.repo)
			}
			for _, l := range []string{"builder:tinker", "priority:p0", "loop:ready"} {
				if f.repo.Labels[l] == 0 {
					t.Errorf("label %s was not made", l)
				}
			}
			got := f.repo.Files("main")
			if len(got) != len(files) {
				t.Errorf("main holds %d files, the plan %d", len(got), len(files))
			}
			for _, p := range files {
				if got[p] == "" {
					t.Errorf("main lacks %s", p)
				}
			}
			if !slices.Contains(f.gh.revoked, "user-"+code) {
				t.Errorf("revoked %q", f.gh.revoked)
			}
			check, err := f.store.RepoCheck(context.Background(), humanID, "acme", "app")
			if err != nil || check.MergeGate != tc.gate {
				t.Errorf("saved %+v, %v", check, err)
			}
			wants(t, f.body("/repos"), "acme/app", `href="/repos/acme/app/doctor"`)
			// The plan is spent.
			if rec := f.get(createAt + "/plan"); rec.Header().Get("Location") != createAt+"/result" {
				t.Errorf("plan page after: %d", rec.Code)
			}
		})
	}
}

// AC-5: what is wrong is said on its field, before anyone signs in.
func TestCreateFormProblems(t *testing.T) {
	f := newCreateFixture(t)
	const badName = `<p class="invalid">Use up to 100 letters`
	for name, tc := range map[string]struct {
		over map[string]string
		want string
	}{
		"empty name":     {map[string]string{"name": " "}, badName},
		"a space":        {map[string]string{"name": "my app"}, badName},
		"a path":         {map[string]string{"name": "../app"}, badName},
		"dots":           {map[string]string{"name": ".."}, badName},
		".git":           {map[string]string{"name": "app.git"}, badName},
		"no owner":       {map[string]string{"owner": ""}, `<p class="invalid">Name the GitHub organization`},
		"owner a path":   {map[string]string{"owner": "acme/x"}, `<p class="invalid">Name the GitHub organization`},
		"no stack":       {map[string]string{"stack": ""}, `<p class="invalid">Choose worker, node, go or static`},
		"visibility":     {map[string]string{"visibility": "internal"}, `<p class="invalid">Choose private or public.`},
		"unknown gate":   {map[string]string{"gate": "none"}, `<p class="invalid">Choose chuck or owner.`},
		"deploy and e2e": {map[string]string{"deploy": "on"}, `<p class="invalid">Creating a repo does not support deploy`},
	} {
		t.Run(name, func(t *testing.T) {
			over := map[string]string{"visibility": "public", "test": "go test -short ./...", "risk": "db/**", "wip": "3"}
			for k, v := range tc.over {
				over[k] = v
			}
			rec := f.postForm("/repos/new", f.createFields(over))
			if rec.Code != http.StatusOK || cookieNamed(rec, setupCookie) != nil {
				t.Fatalf("%d to %q", rec.Code, rec.Header().Get("Location"))
			}
			body := rec.Body.String()
			wants(t, body, tc.want, "No plan yet.", `name="test" value="go test -short ./..."`, "db/**</textarea>",
				`name="wip" inputmode="numeric" value="3"`, `<option value="tinker" selected>`)
			if tc.over["visibility"] == "" {
				wants(t, body, `<option value="public" selected>`)
			}
			if _, bad := tc.over["name"]; !bad {
				wants(t, body, `name="name" value="app"`)
			}
		})
	}
	if len(f.repo.Writes) != 0 {
		t.Errorf("writes %q", f.repo.Writes)
	}
}

// AC-6: a repo that is there is told of and left alone.
func TestCreateOfARepoThatExists(t *testing.T) {
	for name, tc := range map[string]struct {
		repo *repotest.Repo
		over map[string]string
		want []string
	}{
		"with commits": {repotest.New(), nil, []string{"acme/app already exists and has commits. Nothing was changed.", `action="/repos/acme/app/setup"`, "Plan setting it up"}},
		"empty":        {repotest.Empty(), nil, []string{"acme/app already exists, private, with no commits. Nothing was changed.", "Plan finishing it"}},
		"empty, of another visibility": {repotest.Empty(), map[string]string{"visibility": "public"},
			[]string{"acme/app already exists, empty, and is private, not public", "There is no plan."}},
		"with commits, asked to finish": {repotest.New(), map[string]string{"finish": "1"}, []string{"already exists and has commits"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			f.repo = tc.repo
			body, id := f.createPlan(tc.over)
			wants(t, body, tc.want...)
			lacks(t, body, ">Create</button>", ">Finish</button>")
			// There is no plan to press Create on.
			if rec := f.pressCreate(id); rec.Header().Get("Location") != "/repos/new" {
				t.Errorf("press: %d to %q", rec.Code, rec.Header().Get("Location"))
			}
			if len(f.repo.Writes) != 0 {
				t.Errorf("writes %q", f.repo.Writes)
			}
		})
	}

	// One made between the plan and the press is left alone too.
	for name, there := range map[string]*repotest.Repo{"since, empty": repotest.Empty(), "since, with commits": repotest.New()} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			_, id := f.createPlan(nil)
			f.repo = there
			body, _ := f.create(id)
			wants(t, body, "Nothing was applied: no repo was created.", "Show a new plan")
			if len(f.repo.Writes) != 0 {
				t.Errorf("writes %q", f.repo.Writes)
			}
		})
	}
}

// AC-7.
func TestCreateNeedsThePersonsSignIn(t *testing.T) {
	f := newCreateFixture(t)
	check := func(body string) {
		t.Helper()
		wants(t, body, "Nothing was applied: no repo was created.", "did not sign you in as the person", `name="name" value="app"`)
		lacks(t, body, repoLink, `name="finish"`)
		if len(f.repo.Writes) != 0 || !f.repo.Missing {
			t.Errorf("writes %q", f.repo.Writes)
		}
	}
	// Cancelled at GitHub.
	_, id := f.createPlan(nil)
	rec := f.pressCreate(id)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := url.Values{"state": {loc.Query().Get("state")}, "error": {"access_denied"}}
	done := f.do(httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil), cookieNamed(rec, setupCookie), f.cookie)
	if done.Header().Get("Location") != createAt+"/result" {
		t.Fatalf("cancelled: %d %s", done.Code, done.Body)
	}
	check(f.body(createAt + "/result"))

	// Finished as someone else.
	_, id = f.createPlan(nil)
	_, to := f.signIn(f.pressCreate(id), humanID+1)
	check(f.body(to))

	// Without the session, its CSRF token or the plan on the page.
	_, id = f.createPlan(nil)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"no session": f.post(createAt+"/apply", f.csrf(f.cookie)),
		"wrong csrf": f.post(createAt+"/apply", "wrong", f.cookie),
		"older plan": f.pressCreate("older"),
		"a set up":   f.press(id),
	} {
		if cookieNamed(rec, setupCookie) != nil || strings.Contains(rec.Header().Get("Location"), "authorize") {
			t.Errorf("%s: %d to %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// AC-8: the page says what was done, and a new plan does the rest.
func TestCreateStoppedPartWay(t *testing.T) {
	const failed = `</td><td class="mono">failed</td>`
	t.Run("the repo", func(t *testing.T) {
		f := newCreateFixture(t)
		f.repo.Fail["POST /orgs/acme/repos"] = http.StatusForbidden
		_, id := f.createPlan(nil)
		body, _ := f.create(id)
		wants(t, body, "Creating the repo failed, so nothing after it ran.", "<td>Create the repo, private"+failed, "not run", "Show a new plan")
		lacks(t, body, repoLink, "doctor, read after", `name="finish"`)
		// A repo that is not there is not listed.
		lacks(t, f.body("/repos"), "acme/app</td>")
	})
	for name, fail := range map[string]string{
		"labels":     "<td>Make 24 labels",
		"auto-merge": "<td>Turn on Allow auto-merge",
		"the seed":   "<td>Push the seed commit to main",
	} {
		t.Run(name, func(t *testing.T) {
			f := newCreateFixture(t)
			undo := func() {}
			switch name {
			case "labels":
				f.repo.Fail["POST /labels"] = http.StatusForbidden
				undo = func() { delete(f.repo.Fail, "POST /labels") }
			case "auto-merge":
				f.repo.NoAutoMerge = true
				undo = func() { f.repo.NoAutoMerge = false }
			case "the seed":
				f.repo.StuckGate = "chuck"
				undo = func() { f.repo.StuckGate = "" }
			}
			_, id := f.createPlan(nil)
			body, _ := f.create(id)
			wants(t, body, "The repo was made, but a step after that failed.", repoLink,
				`<td>Create the repo, private</td><td class="mono">done</td>`, fail+failed,
				`<td>Set merge-gate to chuck</td><td class="mono">not run</td>`,
				`name="finish" value="1"`, "Show a plan for the rest")

			undo()
			body, id = f.createPlan(map[string]string{"finish": "1"})
			wants(t, body, "Already there, <strong>private</strong>, with no commits.", ">Finish</button>")
			body, _ = f.create(id)
			wants(t, body, "The repo was created as planned.", repoLink)
			if f.repo.Gate != "chuck" || !f.repo.AutoMerge || len(f.repo.Files("main")) == 0 {
				t.Errorf("finished as gate %q, auto-merge %v", f.repo.Gate, f.repo.AutoMerge)
			}
		})
	}
	// Once the first commit is in, Set up does the rest.
	t.Run("the last gate", func(t *testing.T) {
		f := newCreateFixture(t)
		f.repo.FailGate = "chuck"
		_, id := f.createPlan(nil)
		body, _ := f.create(id)
		wants(t, body, "The repo was made, but a step after that failed.", repoLink,
			`<td>Push the seed commit to main</td><td class="mono">done</td>`, "<td>Set merge-gate to chuck"+failed,
			`action="/repos/acme/app/setup"`, "Show a plan for the rest")
		lacks(t, body, `action="/repos/new"`)

		f.repo.FailGate = ""
		_, to := f.signIn(f.postForm(setupPath, f.createFields(nil)), humanID)
		plan := f.body(to)
		wants(t, plan, `<span class="mono">owner</span> → <span class="mono">chuck</span>`, "None: no file differs.")
		body, _ = f.apply(planIDRe.FindStringSubmatch(plan)[1])
		wants(t, body, "The plan was applied.")
		if f.repo.Gate != "chuck" || len(f.repo.Pulls) != 0 {
			t.Errorf("gate %q, pulls %q", f.repo.Gate, f.repo.Pulls)
		}
	})
}

// Set up refuses a repo with no commit before it writes anything, and hands
// it to the Create form with the settings chosen.
func TestSetUpOfARepoWithNoCommit(t *testing.T) {
	f := newCreateFixture(t)
	f.repo = repotest.Empty()
	f.repo.GitDir = t.TempDir()
	_, to := f.signIn(f.postForm(setupPath, f.createFields(map[string]string{"gate": "owner"})), humanID)
	body := f.body(to)
	wants(t, body, "acme/app has no commit yet", "Nothing was changed.", `action="/repos/new"`,
		`name="visibility" value="private"`, `name="gate" value="owner"`, `name="finish" value="1"`, "Plan finishing it")
	lacks(t, body, ">Apply</button>", "There is no plan.")
	if len(f.repo.Writes) != 0 {
		t.Errorf("writes %q", f.repo.Writes)
	}

	// With no stack chosen there is none to guess, so it is asked for here.
	lacks(t, body, `<select name="stack"`)
	_, to = f.signIn(f.postForm(setupPath, f.createFields(map[string]string{"stack": ""})), humanID)
	wants(t, f.body(to), `<select name="stack" required>`, `<option value="static">`)

	body, id := f.createPlan(map[string]string{"gate": "owner", "finish": "1"})
	wants(t, body, "with no commits. This finishes it.")
	body, _ = f.create(id)
	wants(t, body, "The repo was created as planned.")
	if len(f.repo.Files("main")) == 0 || f.repo.Gate != "owner" {
		t.Errorf("gate %q, files %d", f.repo.Gate, len(f.repo.Files("main")))
	}
}

// The way from Create to Set up keeps the settings chosen.
func TestCreateHandsItsSettingsToSetUp(t *testing.T) {
	f := newCreateFixture(t)
	f.repo = repotest.New()
	body, _ := f.createPlan(map[string]string{"gate": "owner", "wip": "4"})
	form := body[strings.Index(body, `action="/repos/acme/app/setup"`):]
	wants(t, form, `name="gate" value="owner"`, `name="wip" value="4"`, `name="stack" value="go"`, "Plan setting it up")
}
