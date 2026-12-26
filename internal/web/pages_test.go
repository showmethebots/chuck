package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/memory"
)

const hostile = `<script>alert(1)</script>`

type pagesFixture struct {
	*authFixture
	cookie *http.Cookie
	pages  *Pages
}

func newPagesFixture(t *testing.T) *pagesFixture {
	t.Helper()
	f := newAuthFixture(t)
	p := &Pages{Store: f.store, Log: f.auth.Log, MonthlyCapUSD: 100, PerRepoCapUSD: 40, Now: f.clock}
	srv := &Server{Log: f.auth.Log, Auth: f.auth, Pages: p}
	f.h = srv.Handler()
	return &pagesFixture{authFixture: f, cookie: f.login("code-1"), pages: p}
}

func (f *pagesFixture) get(path string) *httptest.ResponseRecorder {
	return f.do(httptest.NewRequest(http.MethodGet, path, nil), f.cookie)
}

// seeded fills the store: one repo with an issue, its PR, a run with a
// verdict and evidence, a webhook and spend, and a second repo with a run
// of its own.
type seeded struct {
	run, otherRun        int64
	png, html, otherEvid int64
}

func (f *pagesFixture) seed() seeded {
	f.t.Helper()
	ctx := context.Background()
	s := f.store
	at := f.clock().Add(-2 * time.Hour)
	must := func(err error) {
		f.t.Helper()
		if err != nil {
			f.t.Fatal(err)
		}
	}
	repo, err := s.UpsertRepo(ctx, memory.Repo{Owner: "showmethebots", Name: "demos", InstallationID: 7, AppOwner: "showmethebots", DefaultBranch: "main", Enabled: true})
	must(err)
	must(s.SetRepoConfig(ctx, repo, `{"wip_limit":1,"note":"`+strings.ReplaceAll(hostile, `"`, `\"`)+`"}`, "0123456789abcdef", at))
	other, err := s.UpsertRepo(ctx, memory.Repo{Owner: "showmethebots", Name: "other", InstallationID: 7, AppOwner: "showmethebots", DefaultBranch: "main"})
	must(err)
	c, err := s.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 5, Title: "Add a thing " + hostile}, To: "in-pr", InputKind: "dashboard", Actor: "cwinters8"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 6, Title: "PR for #5", IssueNumber: 5}, To: "review", InputKind: "webhook", InputRef: "d-1", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 7, Title: "Stuck"}, To: "needs-human", InputKind: "tick", Reason: "review rounds used up", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 8, Title: "Next"}, To: "ready", InputKind: "dashboard", Actor: "cwinters8"},
		memory.Change{New: &memory.Item{RepoID: other, Kind: memory.KindIssue, Number: 1, Title: "Elsewhere"}, To: "building", InputKind: "dashboard", Actor: "cwinters8"},
	)
	must(err)
	pr, otherItem := c[1].ItemID, c[4].ItemID
	run, err := s.InsertRun(ctx, memory.Run{ItemID: pr, Stage: "review", Image: "img", Model: "claude-x", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "review", Ref: "abc", TokenHash: memory.HashToken("t1"), DeadlineAt: at.Add(time.Hour)}, at)
	must(err)
	must(s.MarkRunRunning(ctx, run.ID, at))
	must(s.AddRunUsage(ctx, run.ID, 1.25, 1000, 200, at))
	must(s.InsertEvidence(ctx, run.ID, []memory.Evidence{
		{Path: "shots/home.png", ContentType: "image/png", Content: pngBytes},
		{Path: "report.html", ContentType: "image/png", Content: []byte("<html><body>" + hostile)},
	}, at))
	must(s.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: `{"verdict":"clean","note":"` + strings.ReplaceAll(hostile, `"`, `\"`) + `"}`, LogTail: "log " + hostile}, at))
	orun, err := s.InsertRun(ctx, memory.Run{ItemID: otherItem, Stage: "build", Image: "img", Model: "claude-x", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "build", Ref: "main", TokenHash: memory.HashToken("t2"), DeadlineAt: at.Add(time.Hour)}, at)
	must(err)
	must(s.InsertEvidence(ctx, orun.ID, []memory.Evidence{{Path: "o.png", Content: pngBytes}}, at))
	_, _, err = s.InsertWebhook(ctx, memory.Webhook{DeliveryID: "d-1", Event: "pull_request", Action: "opened", Repo: "showmethebots/demos", SenderLogin: hostile, Payload: []byte(`{}`), ReceivedAt: at})
	must(err)
	ev, err := s.EvidenceForRun(ctx, run.ID)
	must(err)
	oev, err := s.EvidenceForRun(ctx, orun.ID)
	must(err)
	out := seeded{run: run.ID, otherRun: orun.ID, otherEvid: oev[0].ID}
	for _, e := range ev {
		if e.Path == "report.html" {
			out.html = e.ID
		} else {
			out.png = e.ID
		}
	}
	return out
}

func checkPageHeaders(t *testing.T, path string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Security-Policy"); got != PageCSP {
		t.Errorf("%s: CSP = %q", path, got)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s: no nosniff", path)
	}
	body := rec.Body.String()
	if strings.Contains(body, hostile) {
		t.Errorf("%s: unescaped markup from the store reached the page", path)
	}
	// No inline script: the only <script> is the one under /static/.
	if n := strings.Count(body, "<script"); n != strings.Count(body, `<script src="/static/chuck.js" defer></script>`) {
		t.Errorf("%s: inline script on the page", path)
	}
	if strings.Contains(body, " style=") || strings.Contains(body, "<style") || strings.Contains(body, " on") && strings.Contains(body, "=\"javascript") {
		t.Errorf("%s: inline style or handler on the page", path)
	}
}

var pagePaths = []string{"/", "/repos", "/r/showmethebots/demos", "/webhooks", "/spend"}

func TestEveryPageWithAnEmptyStore(t *testing.T) {
	f := newPagesFixture(t)
	for _, path := range pagePaths {
		rec := f.get(path)
		want := http.StatusOK
		if strings.HasPrefix(path, "/r/") {
			want = http.StatusNotFound // no such repo yet
		}
		if rec.Code != want {
			t.Errorf("%s: status %d, want %d: %s", path, rec.Code, want, rec.Body)
			continue
		}
		checkPageHeaders(t, path, rec)
		if want == http.StatusOK && !strings.Contains(rec.Body.String(), `class="empty"`) && !strings.Contains(rec.Body.String(), "Nothing needs you") {
			t.Errorf("%s: no empty-state text", path)
		}
	}
}

func TestEveryPageWithAFullStore(t *testing.T) {
	f := newPagesFixture(t)
	s := f.seed()
	cases := map[string][]string{
		"/":                          {"Needs you", "review rounds used up", "$1.25", "/r/showmethebots/demos/i/7"},
		"/?tab=moving":               {"Next", "Elsewhere", "/runs/" + itoa(s.otherRun)},
		"/repos":                     {"showmethebots/demos", "read-only", "0123456", "$1.25", "/runs/" + itoa(s.otherRun)},
		"/r/showmethebots/demos":     {"needs-human", "in-pr", "review", "#5", "#6", "PR for #5", "wip_limit", "&lt;script&gt;"},
		"/r/showmethebots/demos/i/5": {"in-pr", "#6", "cwinters8", "https://github.com/showmethebots/demos/issues/5"},
		"/r/showmethebots/demos/i/6": {"review", "Serves", "/runs/" + itoa(s.run), "d-1", "$1.25"},
		"/r/showmethebots/demos/i/7": {"needs-human", "review rounds used up", "card pop"},
		"/r/showmethebots/demos/runs/" + itoa(s.run): {"finished", "claude-x", "&#34;verdict&#34;", "shots/home.png", "report.html", "<img src=\"/r/showmethebots/demos/runs/" + itoa(s.run) + "/evidence/" + itoa(s.png) + "\"", "log &lt;script&gt;"},
		"/webhooks": {"pull_request.opened", "d-1", "not yet"},
		"/spend":    {"showmethebots/demos", "$1.25", "$100.00", "$40.00", "available"},
		"/r/showmethebots/other/runs/" + itoa(s.otherRun): {"launching", "o.png"},
	}
	for path, wants := range cases {
		rec := f.get(path)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d: %s", path, rec.Code, rec.Body)
			continue
		}
		checkPageHeaders(t, path, rec)
		for _, w := range wants {
			if !strings.Contains(rec.Body.String(), w) {
				t.Errorf("%s: missing %q", path, w)
			}
		}
	}
	// Only image evidence gets a thumbnail: the HTML file is a link.
	run := f.get("/r/showmethebots/demos/runs/" + itoa(s.run)).Body.String()
	if strings.Contains(run, `<img src="/r/showmethebots/demos/runs/`+itoa(s.run)+`/evidence/`+itoa(s.html)+`"`) {
		t.Error("HTML evidence was given an <img>")
	}
}

func TestSpendShowsTheExhaustedFlag(t *testing.T) {
	f := newPagesFixture(t)
	if err := f.store.SetAPIKeyExhaustedUntil(context.Background(), f.clock().Add(24*time.Hour), f.clock()); err != nil {
		t.Fatal(err)
	}
	if body := f.get("/spend").Body.String(); !strings.Contains(body, "exhausted until") {
		t.Errorf("spend page lacks the exhausted flag:\n%s", body)
	}
}

func TestPagesRefuseWhatIsNotThere(t *testing.T) {
	f := newPagesFixture(t)
	s := f.seed()
	for _, path := range []string{
		"/r/showmethebots/nope",
		"/r/showmethebots/demos/i/99",
		"/r/showmethebots/demos/i/abc",
		"/r/showmethebots/demos/i/-1",
		"/r/showmethebots/demos/runs/999",
		"/r/showmethebots/demos/runs/x",
		// Another repo's run, and another run's evidence, under this repo.
		"/r/showmethebots/demos/runs/" + itoa(s.otherRun),
		"/r/showmethebots/demos/runs/" + itoa(s.run) + "/evidence/" + itoa(s.otherEvid),
		"/r/showmethebots/other/runs/" + itoa(s.run) + "/evidence/" + itoa(s.png),
		"/r/showmethebots/demos/runs/" + itoa(s.run) + "/evidence/zz",
	} {
		if rec := f.get(path); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, rec.Code)
		}
	}
}

func TestEvidenceRouteServesBySniffedType(t *testing.T) {
	f := newPagesFixture(t)
	s := f.seed()
	base := "/r/showmethebots/demos/runs/" + itoa(s.run) + "/evidence/"
	png := f.get(base + itoa(s.png))
	if png.Code != http.StatusOK || png.Header().Get("Content-Type") != "image/png" ||
		!strings.HasPrefix(png.Header().Get("Content-Disposition"), "inline") {
		t.Errorf("png: %d %v", png.Code, png.Header())
	}
	html := f.get(base + itoa(s.html))
	if html.Code != http.StatusOK || html.Header().Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(html.Header().Get("Content-Disposition"), "attachment") ||
		html.Header().Get("Content-Security-Policy") != evidenceCSP {
		t.Errorf("html claimed png: %d %v", html.Code, html.Header())
	}
}

func TestPagesNeedALogin(t *testing.T) {
	f := newPagesFixture(t)
	s := f.seed()
	for _, path := range append(pagePaths,
		"/r/showmethebots/demos/i/5",
		"/r/showmethebots/demos/runs/"+itoa(s.run),
		"/r/showmethebots/demos/runs/"+itoa(s.run)+"/evidence/"+itoa(s.png)) {
		rec := f.do(httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/signin" {
			t.Errorf("%s without a session: %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
		if strings.Contains(rec.Body.String(), "showmethebots/demos") {
			t.Errorf("%s leaked content without a session", path)
		}
	}
	// A page is GET only; POST is not a way around the session either.
	if rec := f.do(httptest.NewRequest(http.MethodPost, "/spend", nil)); rec.Code == http.StatusOK {
		t.Errorf("POST /spend: %d", rec.Code)
	}
}

func TestStaticAssetsAreServedWithThePageHeaders(t *testing.T) {
	f := newPagesFixture(t)
	for path, ctype := range map[string]string{"/static/chuck.css": "text/css", "/static/chuck.js": "text/javascript"} {
		rec := f.do(httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), ctype) {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		checkPageHeaders(t, path, rec)
	}
	if rec := f.do(httptest.NewRequest(http.MethodGet, "/static/", nil)); rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "<a href") {
		t.Error("/static/ lists its directory")
	}
}

func TestLayoutLinksTheScriptAndLogout(t *testing.T) {
	f := newPagesFixture(t)
	body := f.get("/").Body.String()
	for _, want := range []string{`<script src="/static/chuck.js" defer></script>`, `action="/logout"`, `name="csrf" value="` + f.csrf(f.cookie) + `"`, `data-refresh="30"`} {
		if !strings.Contains(body, want) {
			t.Errorf("home page lacks %s", want)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// fakeIssues answers OpenIssues from a fixed list, or with err.
type fakeIssues struct {
	issues []github.Issue
	more   bool
	err    error
	repos  []string
}

func (f *fakeIssues) OpenIssues(_ context.Context, r memory.Repo) ([]github.Issue, bool, error) {
	f.repos = append(f.repos, r.Owner+"/"+r.Name)
	return f.issues, f.more, f.err
}

func TestRepoPageListsOpenIssuesNotInTheLoop(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	lister := &fakeIssues{issues: []github.Issue{
		{Number: 12, Title: "New idea " + hostile},
		{Number: 5, Title: "Add a thing (in the loop as an issue)"},
		{Number: 6, Title: "PR number in the loop"},
		{Number: 11, Title: "Another"},
	}}
	f.pages.Issues = lister
	rec := f.get("/r/showmethebots/demos")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	checkPageHeaders(t, "/r/showmethebots/demos", rec)
	body := rec.Body.String()
	if fmt.Sprint(lister.repos) != "[showmethebots/demos]" {
		t.Errorf("lister asked for %v", lister.repos)
	}
	_, outside, ok := strings.Cut(body, "Open issues not in the loop")
	if !ok {
		t.Fatal("no open-issues section")
	}
	outside, _, _ = strings.Cut(outside, "<h2>")
	for _, want := range []string{"https://github.com/showmethebots/demos/issues/12", "#11", "New idea &lt;script&gt;",
		`<input type="hidden" name="number" value="12">`, `<input type="hidden" name="number" value="11">`} {
		if !strings.Contains(outside, want) {
			t.Errorf("section lacks %s", want)
		}
	}
	for _, gone := range []string{"/issues/5\"", "/issues/6\"", "in the loop as an issue", "PR number in the loop"} {
		if strings.Contains(outside, gone) {
			t.Errorf("section lists an item already in the loop: %s", gone)
		}
	}
	if strings.Contains(outside, "Older ones") {
		t.Error("more-issues note without a full page")
	}
	if strings.Count(outside, `name="csrf" value="`+f.csrf(f.cookie)+`"`) != 2 {
		t.Error("intake buttons do not carry the session's CSRF token")
	}

	lister.more = true
	if b := f.get("/r/showmethebots/demos").Body.String(); !strings.Contains(b, "Older ones may also be outside the loop") {
		t.Error("no note when GitHub had more than one page")
	}

	// A read-only repo lists them but draws no button.
	b := f.get("/r/showmethebots/other").Body.String()
	if !strings.Contains(b, "/issues/12") || strings.Contains(b, `class="act"`) {
		t.Error("read-only repo: want the list without buttons")
	}

	// Everything open already in the loop.
	lister.issues, lister.more = []github.Issue{{Number: 5}}, false
	if b := f.get("/r/showmethebots/demos").Body.String(); !strings.Contains(b, "Every open issue is in the loop.") {
		t.Error("no empty text when every open issue is in the loop")
	}
}

func TestRepoPageSurvivesGitHubFailing(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	f.pages.Issues = &fakeIssues{err: errors.New("secret-ish upstream detail")}
	rec := f.get("/r/showmethebots/demos")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Could not read the open issues from GitHub") || !strings.Contains(body, "#5") {
		t.Error("want the failure text and the rest of the page")
	}
	if strings.Contains(body, "secret-ish") {
		t.Error("the error's text reached the page")
	}
}

func TestRepoPageWithoutAListerHasNoSection(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	if strings.Contains(f.get("/r/showmethebots/demos").Body.String(), "Open issues not in the loop") {
		t.Error("section drawn with no lister")
	}
}

// deadlineIssues records the deadline its context carries.
type deadlineIssues struct {
	deadline time.Time
	ok       bool
}

func (d *deadlineIssues) OpenIssues(ctx context.Context, _ memory.Repo) ([]github.Issue, bool, error) {
	d.deadline, d.ok = ctx.Deadline()
	return nil, false, nil
}

func TestRepoPageBoundsTheGitHubRead(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	d := &deadlineIssues{}
	f.pages.Issues = d
	start := time.Now()
	if rec := f.get("/r/showmethebots/demos"); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if !d.ok || d.deadline.Before(start.Add(issuesTimeout)) || d.deadline.After(time.Now().Add(issuesTimeout)) {
		t.Fatalf("GitHub read deadline %v (set %v), want within %v", d.deadline.Sub(start), d.ok, issuesTimeout)
	}
}

func TestReposPageNamesReposThatNeedABuilder(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	if body := f.get("/repos").Body.String(); strings.Contains(body, "Needs a builder") {
		t.Error("home names a repo as needing a builder with nothing unstaffed")
	}
	ctx := context.Background()
	other, err := f.store.RepoByName(ctx, "showmethebots", "other")
	if err != nil {
		t.Fatal(err)
	}
	at := f.clock()
	if _, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: other.ID, Kind: memory.KindIssue, Number: 2, Title: "Waiting " + hostile}, To: "unstaffed", InputKind: "tick", Reason: "the repo's loop.json names no builder", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: other.ID, Kind: memory.KindIssue, Number: 3, Title: "Also waiting"}, To: "unstaffed", InputKind: "tick", Actor: "chuck"},
	); err != nil {
		t.Fatal(err)
	}
	rec := f.get("/repos")
	checkPageHeaders(t, "/repos", rec)
	body := rec.Body.String()
	section, _, ok := strings.Cut(body, "</section>")
	if !ok || !strings.Contains(section, "Needs a builder") {
		t.Fatalf("home has no needs-a-builder section:\n%s", body)
	}
	if !strings.Contains(section, `<a href="/r/showmethebots/other">showmethebots/other</a>: 2 unstaffed`) {
		t.Errorf("section does not name showmethebots/other with 2 unstaffed:\n%s", section)
	}
	if strings.Contains(section, "showmethebots/demos") {
		t.Error("section names a repo with nothing unstaffed")
	}
	// The repos table counts them too, apart from queued, and flags the row.
	if !strings.Contains(body, `<tr class="attention">
  <td><a href="/r/showmethebots/other">`) {
		t.Error("the other repo's row is not flagged for attention")
	}
	if !strings.Contains(body, "<td>0</td><td>2</td><td>0</td>") {
		t.Errorf("the other repo's row lacks queued 0, unstaffed 2, escalations 0:\n%s", body)
	}
}
