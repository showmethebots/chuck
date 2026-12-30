package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// IssueLister reads a repo's newest open issues, PRs left out. more
// reports that there were more than it read.
type IssueLister interface {
	OpenIssues(ctx context.Context, repo memory.Repo) (issues []github.Issue, more bool, err error)
}

// issuesTimeout bounds the repo page's GitHub read, so a slow GitHub
// slows the page by at most this much.
const issuesTimeout = 5 * time.Second

// webhookPageSize is how many deliveries /webhooks shows.
const webhookPageSize = 200

// PageStore is the part of the store the dashboard pages read.
type PageStore interface {
	Repos(ctx context.Context) ([]memory.Repo, error)
	RepoByName(ctx context.Context, owner, name string) (memory.Repo, error)
	Items(ctx context.Context, repoID int64) ([]memory.Item, error)
	ItemByID(ctx context.Context, id int64) (memory.Item, error)
	ItemByNumber(ctx context.Context, repoID int64, kind string, number int) (memory.Item, error)
	InsertAnswer(ctx context.Context, a memory.Answer, at time.Time) error
	Tryouts(ctx context.Context, repoID int64) (map[int64]memory.Tryout, error)
	DoctorOf(ctx context.Context, repoID int64) (memory.Doctor, bool, error)
	LatestPowers(ctx context.Context, itemID int64) (memory.Powers, bool, error)
	LatestWarden(ctx context.Context, itemID int64) (memory.Warden, bool, error)
	WardenSpend(ctx context.Context, since time.Time) (float64, error)
	RecordTryout(ctx context.Context, t memory.Tryout, at time.Time) (bool, error)
	Transitions(ctx context.Context, itemID int64) ([]memory.Transition, error)
	AllRunsForItem(ctx context.Context, itemID int64) ([]memory.Run, error)
	OpenRuns(ctx context.Context) ([]memory.Run, error)
	RunByID(ctx context.Context, id int64) (memory.Run, error)
	EvidenceForRun(ctx context.Context, runID int64) ([]memory.Evidence, error)
	EvidenceContent(ctx context.Context, id int64) ([]byte, error)
	EvidenceHead(ctx context.Context, id int64, n int) ([]byte, error)
	RecentWebhooks(ctx context.Context, limit int) ([]memory.Webhook, error)
	LatestVerdicts(ctx context.Context, repoID int64, stage string) (map[int64]memory.Verdict, error)
	LatestApprovedVerdicts(ctx context.Context, repoID int64, stage string) (map[int64]string, error)
	LatestTransition(ctx context.Context, itemID int64) (memory.Transition, error)
	SpendForMonth(ctx context.Context, t time.Time) ([]memory.Spend, error)
	APIKeyExhaustedUntil(ctx context.Context) (time.Time, error)
	SaveRepoChecks(ctx context.Context, userID int64, checks []memory.RepoCheck, finished bool, at time.Time) error
	SaveRepoCheck(ctx context.Context, userID int64, c memory.RepoCheck, at time.Time) error
	RepoChecks(ctx context.Context, userID int64) ([]memory.RepoCheck, error)
	RepoCheck(ctx context.Context, userID int64, owner, name string) (memory.RepoCheck, error)
}

// Pages is the dashboard: every page the spec lists, each behind a
// session and served through Page, and with Actions set, the buttons the
// spec lists, each a POST behind Auth.Action.
type Pages struct {
	Store PageStore
	// Actions applies button presses. Nil mounts no action routes and
	// draws no buttons: the pages are read-only.
	Actions Actor
	// Issues reads a repo's open issues from GitHub for the repo page's
	// "open issues not in the loop". Nil leaves that section out.
	Issues IssueLister
	// IssueAuthors are the bots, besides humans, whose issues Approve all
	// may take (config issue_authors, #113).
	IssueAuthors []int64
	// Survey is what /repos' Refresh and the read after an apply hold each
	// repo to (#140). survey fills in its CodeOwner.
	Survey doctor.SurveyOptions
	Log    *slog.Logger
	// MonthlyCapUSD and PerRepoCapUSD are spend.monthly_usd and
	// spend.per_repo_monthly_usd, shown on /spend.
	MonthlyCapUSD float64
	PerRepoCapUSD float64
	// WardenCapUSD is warden.monthly_usd: the cap on the warden's reviewer,
	// apart from the two above (#200); 0 when it has no settings.
	WardenCapUSD float64
	// Now defaults to time.Now.
	Now func() time.Time

	tmpl map[string]*template.Template
	// auth signs a person in again for an approval (stepup.go); Mount sets it.
	auth *Auth
	// plans holds each Set up and Create plan in memory (#141, #143).
	plansMu sync.Mutex
	plans   map[planKey]shownPlan
	// refusals holds why a press was refused, for the page it goes back
	// to (refusal.go).
	refusalsMu sync.Mutex
	refusals   map[string]heldRefusal
	refusalSeq uint64
}

func (p *Pages) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

var pageNames = []string{"home", "repos", "repo", "item", "run", "webhooks", "spend", "doctor", "setup", "setupplan", "setupresult", "create", "createplan", "createresult"}

// refresh is how often, in seconds, chuck.js reloads a page that shows
// work in progress.
var refresh = map[string]int{"home": 30, "repos": 30, "item": 30, "run": 30}

func (p *Pages) parse() error {
	funcs := template.FuncMap{
		"ago":        func(t time.Time) string { return since(p.now(), t) },
		"stamp":      stamp,
		"usd":        func(v float64) string { return fmt.Sprintf("$%.2f", v) },
		"short":      shortSHA,
		"clip":       func(s string) string { return clip(titleClip, s) },
		"spans":      spans,
		"fold":       fold,
		"prose":      proseOf,
		"whole":      proseWhole,
		"pretty":     prettyJSON,
		"ms":         func(n int64) string { return (time.Duration(n) * time.Millisecond).String() },
		"ghIssue":    func(o, r string, n int) string { return fmt.Sprintf("https://github.com/%s/%s/issues/%d", o, r, n) },
		"ghPR":       func(o, r string, n int) string { return fmt.Sprintf("https://github.com/%s/%s/pull/%d", o, r, n) },
		"stateLabel": stateLabel,
		"wordsOf":    wordsOf,
	}
	p.tmpl = map[string]*template.Template{}
	for _, name := range pageNames {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/setupparts.html", "templates/"+name+".html")
		if err != nil {
			return err
		}
		p.tmpl[name] = t
	}
	return nil
}

// Mount adds the pages to mux, each behind a's session check. It fails
// only if a template does not parse.
func (p *Pages) Mount(mux *http.ServeMux, a *Auth) error {
	if err := p.parse(); err != nil {
		return err
	}
	page := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, Page(a.Require(h)))
	}
	page("GET /{$}", p.home)
	page("GET /repos", p.repos)
	page("GET /repos/{owner}/{repo}/doctor", p.doctorPage)
	page("GET /repos/{owner}/{repo}/setup", p.setupPage)
	page("GET /repos/{owner}/{repo}/setup/plan", p.planPage(setUp))
	page("GET /repos/{owner}/{repo}/setup/result", p.resultPage(setUp))
	page("GET /repos/new", p.createPage)
	page("GET /repos/{owner}/{repo}/create/plan", p.planPage(create))
	page("GET /repos/{owner}/{repo}/create/result", p.resultPage(create))
	page("GET /r/{owner}/{repo}", p.repo)
	page("GET /r/{owner}/{repo}/i/{n}", p.item)
	page("GET /r/{owner}/{repo}/runs/{id}", p.run)
	page("GET /r/{owner}/{repo}/runs/{id}/evidence/{eid}", p.evidence)
	page("GET /webhooks", p.webhooks)
	page("GET /spend", p.spend)
	if p.Actions != nil {
		action := func(pattern string, h http.HandlerFunc) {
			mux.Handle(pattern, Page(a.Action(h)))
		}
		p.auth = a
		a.stepUp = p.approved
		action("POST /repos/refresh", p.refreshRepos)
		action("POST /repos/{owner}/{repo}/setup", p.showPlan)
		action("POST /repos/{owner}/{repo}/setup/apply", p.applyPlan(setUp))
		action("POST /repos/new", p.showCreatePlan)
		action("POST /repos/{owner}/{repo}/create/apply", p.applyPlan(create))
		action("POST /r/{owner}/{repo}/intake", p.intake)
		action("POST /r/{owner}/{repo}/i/{n}/act", p.act)
		action("POST /r/{owner}/{repo}/i/{n}/answer", p.answer)
		action("POST /r/{owner}/{repo}/i/{n}/sendback", p.sendBack)
		action("POST /r/{owner}/{repo}/i/{n}/tried", p.tried)
		action("POST /r/{owner}/{repo}/runs/{id}/cancel", p.cancel)
	}
	static, _ := fs.Sub(staticFS, "static")
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.Handle("GET /static/", Page(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Files only: no directory listings.
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})))
	// The places iOS and browsers look for an icon when a page names none
	// they can read (#177): the mascot, without a session, like /static/.
	for path, name := range rootIcons {
		mux.Handle("GET "+path, Page(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := fs.ReadFile(static, name)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(b)
		})))
	}
	return nil
}

// rootIcons maps each root icon path to the file under static/ it serves.
// favicon.ico is a PNG: every browser takes one there by its type.
var rootIcons = map[string]string{
	"/apple-touch-icon.png":             "apple-touch-icon.png",
	"/apple-touch-icon-precomposed.png": "apple-touch-icon.png",
	"/favicon.ico":                      "favicon.png",
}

// render executes the page into a buffer first, so a template error is a
// clean 500 rather than half a page.
func (p *Pages) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	sess, _ := SessionFrom(r.Context())
	// Action forms inside a page carry the session's CSRF token too.
	if m, ok := data.(map[string]any); ok {
		m["CSRF"] = sess.CSRF
	}
	var buf bytes.Buffer
	err := p.tmpl[name].Execute(&buf, map[string]any{"Title": title, "Login": sess.Login, "CSRF": sess.CSRF, "Refresh": refresh[name], "Page": name, "D": data})
	if err != nil {
		p.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(buf.Bytes())
}

// fail answers 404 for anything the store does not have and 500, logged,
// for anything else. The error's text never reaches the page.
func (p *Pages) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, memory.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	p.Log.Error("dashboard page failed", "path", r.URL.Path, "err", err)
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

type repoRow struct {
	Repo memory.Repo
	// Known is a repo chuck holds; the rest only a refresh has seen.
	Known                       bool
	Check                       checkCells
	Active, Queued, Escalations int
	// Unstaffed counts approved items waiting because the repo's
	// loop.json names no builder: the sign the repo needs one.
	Unstaffed int
	SpendUSD  float64
}

type openRun struct {
	Run  memory.Run
	Repo memory.Repo
	Item memory.Item
}

// repos is every repo chuck knows, with its counts and spend, every other
// repo the person's last refresh saw (#140), and what is running now. It
// reads nothing from GitHub. The home page is the inbox (inbox.go).
func (p *Pages) repos(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	repos, err := p.Store.Repos(ctx)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	spend, err := p.Store.SpendForMonth(ctx, p.now())
	if err != nil {
		p.fail(w, r, err)
		return
	}
	sess, _ := SessionFrom(ctx)
	checks, err := p.Store.RepoChecks(ctx, sess.UserID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	checked := map[string]memory.RepoCheck{}
	for _, c := range checks {
		checked[strings.ToLower(c.Owner+"/"+c.Name)] = c
	}
	known := map[string]bool{}
	byRepo := map[int64]memory.Repo{}
	var rows, unstaffed []repoRow
	for _, rp := range repos {
		byRepo[rp.ID] = rp
		items, err := p.Store.Items(ctx, rp.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		row := repoRow{Repo: rp, Known: true}
		key := strings.ToLower(rp.Owner + "/" + rp.Name)
		known[key] = true
		if c, ok := checked[key]; ok {
			row.Check = cellsFor(c)
		}
		for _, it := range items {
			switch {
			case loop.State(it.State).Active():
				row.Active++
			case it.State == string(loop.StateReady):
				row.Queued++
			case it.State == string(loop.StateUnstaffed):
				row.Unstaffed++
			case it.State == string(loop.StateNeedsHuman):
				row.Escalations++
			}
		}
		for _, s := range spend {
			if s.RepoID == rp.ID {
				row.SpendUSD += s.USD
			}
		}
		rows = append(rows, row)
		if row.Unstaffed > 0 {
			unstaffed = append(unstaffed, row)
		}
	}
	for _, c := range checks {
		if !known[strings.ToLower(c.Owner+"/"+c.Name)] {
			rows = append(rows, repoRow{Repo: memory.Repo{Owner: c.Owner, Name: c.Name}, Check: cellsFor(c)})
		}
	}
	runs, err := p.Store.OpenRuns(ctx)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	var open []openRun
	for _, run := range runs {
		it, err := p.Store.ItemByID(ctx, run.ItemID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		open = append(open, openRun{Run: run, Item: it, Repo: byRepo[it.RepoID]})
	}
	p.render(w, r, "repos", "repos", map[string]any{"Repos": rows, "Unstaffed": unstaffed, "Running": open,
		"CanAct": p.Actions != nil, "Refused": p.refusedNotice(r),
		"CanRefresh": p.canRefresh(), "CanCreate": p.canSetup(), "RefreshFailed": r.URL.Query().Get("refresh") == "failed",
		"NotRevoked": r.URL.Query().Get("revoke") == "failed"})
}

// repoFrom loads the {owner}/{repo} in the path.
func (p *Pages) repoFrom(r *http.Request) (memory.Repo, error) {
	return p.Store.RepoByName(r.Context(), r.PathValue("owner"), r.PathValue("repo"))
}

type stateGroup struct {
	State string
	Items []repoItem
}

// approachRow is one approach on the repo page, with Approve all when the
// page can act.
type approachRow struct {
	approach
	Buttons []button
}

// repoItem is one row of the repo page: the item and the buttons its
// state takes.
type repoItem struct {
	memory.Item
	Buttons []button
	Brief   []briefLine
}

func (p *Pages) repo(w http.ResponseWriter, r *http.Request) {
	rp, err := p.repoFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	items, err := p.Store.Items(r.Context(), rp.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	canAct := p.Actions != nil && rp.Enabled
	// The open run of each item, so Re-queue is drawn only where the
	// table would take it. One query for every repo's open runs.
	openByItem := map[int64]*memory.Run{}
	if canAct {
		runs, err := p.Store.OpenRuns(r.Context())
		if err != nil {
			p.fail(w, r, err)
			return
		}
		for i := range runs {
			openByItem[runs[i].ItemID] = &runs[i]
		}
	}
	brief, err := p.briefer(r.Context(), rp.ID, items)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	outside := p.openIssues(r, rp, items)
	// An approach with something to decide is shown above the items, with
	// Approve all checked against GitHub as just read (#113); a parent
	// that is only an approach is not a row of its own while it waits,
	// since it is never built.
	var approaches []approachRow
	// An issue Approve all would take is shown in its approach only, not
	// again as a row with a button of its own.
	inApproach := map[int]bool{}
	for _, it := range items {
		a, ok := brief.approachOf(rp, it, outside.live)
		if !ok || !a.Shown() {
			continue
		}
		row := approachRow{approach: a}
		if canAct {
			row.Buttons = a.Buttons()
			if len(row.Buttons) > 0 && row.Buttons[0].Action == actionApproveAll {
				for _, x := range a.Waiting {
					inApproach[x.Number] = true
				}
			}
		}
		approaches = append(approaches, row)
	}
	// Items come ordered by state, oldest first within each.
	var groups []stateGroup
	for _, it := range items {
		if loop.State(it.State) == loop.StateAwaitingApproval && (brief.parentOnly(it) || inApproach[it.Number]) {
			continue
		}
		if n := len(groups); n == 0 || groups[n-1].State != it.State {
			groups = append(groups, stateGroup{State: it.State})
		}
		row := repoItem{Item: it}
		if canAct {
			// No reviewed sha, so no Approve merge here: the spec's repo
			// page does not list it, and it belongs beside the review it
			// approves, on the item page.
			// Withdraw approval and Take it back are on the item's page:
			// work underway is a list here, not a row of asks.
			for _, b := range brief.approachButtons(it, itemButtons(rp, it, openByItem[it.ID], "")) {
				if b.Action != loop.ActionUnapprove && b.Action != loop.ActionRelease {
					row.Buttons = append(row.Buttons, b)
				}
			}
		}
		if row.Brief, err = brief.lines(r.Context(), it, len(row.Buttons) > 0); err != nil {
			p.fail(w, r, err)
			return
		}
		groups[len(groups)-1].Items = append(groups[len(groups)-1].Items, row)
	}
	checked, err := p.doctorOf(r.Context(), rp, items)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	p.render(w, r, "repo", rp.Owner+"/"+rp.Name, map[string]any{
		"Doctor": checked,
		"Repo":   rp, "Groups": groups, "Approaches": approaches, "Config": prettyJSON(rp.ConfigJSON),
		"CanAct": canAct, "Refused": p.refusedNotice(r), "Outside": outside,
		"NotApproved": r.URL.Query().Get("approval") == "failed", "Answer": answerNotice(r.URL.Query().Get("answer"))})
}

// outsideIssues is the repo page's "open issues not in the loop".
// Failed means GitHub could not be read; the rest of the page still
// renders, and the error is logged, never shown.
type outsideIssues struct {
	Shown        bool
	Failed, More bool
	Issues       []github.Issue
	Limit        int
	// live is every open issue read, in the loop or not, for approaches.
	live liveIssues
}

// openIssues reads the repo's open issues and leaves out every number the
// loop already holds, as an issue or as a PR (they share the numbering).
func (p *Pages) openIssues(r *http.Request, rp memory.Repo, items []memory.Item) outsideIssues {
	if p.Issues == nil {
		return outsideIssues{}
	}
	out := outsideIssues{Shown: true, Limit: github.OpenIssuesPage}
	ctx, cancel := context.WithTimeout(r.Context(), issuesTimeout)
	defer cancel()
	issues, more, err := p.Issues.OpenIssues(ctx, rp)
	if err != nil {
		p.Log.Error("dashboard could not read open issues", "repo", rp.Owner+"/"+rp.Name, "err", err)
		out.Failed = true
		return out
	}
	inLoop := map[int]bool{}
	for _, it := range items {
		inLoop[it.Number] = true
	}
	for _, is := range issues {
		if is.PullRequest == nil && is.Number > 0 && !inLoop[is.Number] {
			out.Issues = append(out.Issues, is)
		}
	}
	out.More = more
	out.live = newLiveIssues(issues, true)
	return out
}

func (p *Pages) item(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rp, err := p.repoFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n <= 0 {
		http.NotFound(w, r)
		return
	}
	it, err := p.itemByNumber(r, rp, n)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	trs, err := p.Store.Transitions(ctx, it.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	runs, err := p.Store.AllRunsForItem(ctx, it.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	all, err := p.Store.Items(ctx, rp.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	// The other side of the issue/PR link.
	var linked []memory.Item
	for _, o := range all {
		if o.ID == it.ID {
			continue
		}
		if (it.Kind == memory.KindIssue && o.Kind == memory.KindPR && o.IssueNumber == it.Number) ||
			(it.Kind == memory.KindPR && o.Kind == memory.KindIssue && o.Number == it.IssueNumber) ||
			(it.Kind == memory.KindIssue && o.RatchetOf == it.Number) {
			linked = append(linked, o)
		}
	}
	var buttons []button
	open := openRunOf(runs)
	if p.Actions != nil {
		buttons = itemButtons(rp, it, open, reviewedSHAOf(runs))
	}
	brief, err := p.briefer(ctx, rp.ID, all)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	if p.Actions != nil {
		buttons = brief.approachButtons(it, buttons)
	}
	var lines []briefLine
	var pr *prView
	var why string
	var holds []string
	if it.Kind == memory.KindPR {
		// A PR's page says what the PR is and why it waits (#185), not
		// the intake brief of the issue it builds.
		issues := map[int]memory.Item{}
		for _, o := range all {
			if o.Kind == memory.KindIssue {
				issues[o.Number] = o
			}
		}
		v := prViewOf(rp, it, issues, runs)
		if v.Powers, err = p.powersOf(ctx, it); err != nil {
			p.fail(w, r, err)
			return
		}
		if v.Warden, err = p.wardenOf(ctx, it); err != nil {
			p.fail(w, r, err)
			return
		}
		pr = &v
		t, err := p.Store.LatestTransition(ctx, it.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		why, holds = prStatus(it, clipKeep(proseMax, t.Reason), v)
	} else if lines, err = brief.lines(ctx, it, len(buttons) > 0); err != nil {
		p.fail(w, r, err)
		return
	}
	// Newest transition first: the latest is what a reader wants.
	sort.SliceStable(trs, func(i, j int) bool { return trs[i].ID > trs[j].ID })
	p.render(w, r, "item", fmt.Sprintf("%s/%s #%d", rp.Owner, rp.Name, it.Number), map[string]any{
		"Repo": rp, "Item": it, "Transitions": trs, "Runs": runs, "Linked": linked, "After": brief.afterOf(rp, it, all),
		"Open": open, "Buttons": buttons, "Brief": lines, "PR": pr, "Why": why, "Holds": holds, "CanAct": p.Actions != nil, "Refused": p.refusedNotice(r),
		"NotApproved": r.URL.Query().Get("approval") == "failed", "Answer": answerNotice(r.URL.Query().Get("answer"))})
}

// runFrom loads the run in the path, refusing one that is not the repo's.
func (p *Pages) runFrom(r *http.Request) (memory.Repo, memory.Item, memory.Run, error) {
	rp, err := p.repoFrom(r)
	if err != nil {
		return rp, memory.Item{}, memory.Run{}, err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return rp, memory.Item{}, memory.Run{}, memory.ErrNotFound
	}
	run, err := p.Store.RunByID(r.Context(), id)
	if err != nil {
		return rp, memory.Item{}, run, err
	}
	it, err := p.Store.ItemByID(r.Context(), run.ItemID)
	if err != nil {
		return rp, it, run, err
	}
	if it.RepoID != rp.ID {
		return rp, it, run, memory.ErrNotFound
	}
	return rp, it, run, nil
}

type evidenceRow struct {
	memory.Evidence
	Inline bool
}

func (p *Pages) run(w http.ResponseWriter, r *http.Request) {
	rp, it, run, err := p.runFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	ev, err := p.Store.EvidenceForRun(r.Context(), run.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	// A thumbnail is shown only for what ServeEvidence would serve inline
	// as an image, so sniff the head of each one.
	rows := make([]evidenceRow, 0, len(ev))
	for _, e := range ev {
		row := evidenceRow{Evidence: e}
		// http.DetectContentType reads at most 512 bytes.
		if b, err := p.Store.EvidenceHead(r.Context(), e.ID, 512); err == nil {
			ct, inline := EvidenceType(b)
			row.Inline = inline && strings.HasPrefix(ct, "image/")
		}
		rows = append(rows, row)
	}
	p.render(w, r, "run", fmt.Sprintf("run %d", run.ID), map[string]any{
		"Repo": rp, "Item": it, "Run": run, "Verdict": prettyJSON(run.VerdictJSON), "Parts": verdictParts(run.VerdictJSON), "Evidence": rows,
		"CanCancel": p.Actions != nil && rp.Enabled && (run.Status == memory.RunLaunching || run.Status == memory.RunRunning),
		"Refused":   p.refusedNotice(r)})
}

func (p *Pages) evidence(w http.ResponseWriter, r *http.Request) {
	_, _, run, err := p.runFrom(r)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	eid, err := strconv.ParseInt(r.PathValue("eid"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ev, err := p.Store.EvidenceForRun(r.Context(), run.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	for _, e := range ev {
		if e.ID != eid {
			continue
		}
		b, err := p.Store.EvidenceContent(r.Context(), e.ID)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		ServeEvidence(w, e, b)
		return
	}
	http.NotFound(w, r)
}

func (p *Pages) webhooks(w http.ResponseWriter, r *http.Request) {
	hooks, err := p.Store.RecentWebhooks(r.Context(), webhookPageSize)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	p.render(w, r, "webhooks", "webhooks", map[string]any{"Hooks": hooks, "Limit": webhookPageSize})
}

type spendRow struct {
	Repo       string
	Credential string
	USD        float64
	Runs       int
}

func (p *Pages) spend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := p.now()
	rows, err := p.Store.SpendForMonth(ctx, now)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	repos, err := p.Store.Repos(ctx)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	names := map[int64]string{}
	for _, rp := range repos {
		names[rp.ID] = rp.Owner + "/" + rp.Name
	}
	var out []spendRow
	var total float64
	for _, s := range rows {
		name, ok := names[s.RepoID]
		if !ok {
			name = fmt.Sprintf("repo %d", s.RepoID)
		}
		out = append(out, spendRow{Repo: name, Credential: s.Credential, USD: s.USD, Runs: s.Runs})
		total += s.USD
	}
	until, err := p.Store.APIKeyExhaustedUntil(ctx)
	if err != nil && !errors.Is(err, memory.ErrNotFound) {
		p.fail(w, r, err)
		return
	}
	var exhausted time.Time
	if until.After(now) {
		exhausted = until
	}
	month := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	wardenUSD, err := p.Store.WardenSpend(ctx, month)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	p.render(w, r, "spend", "spend", map[string]any{
		"Warden": wardenUSD, "WardenCap": p.WardenCapUSD,
		"Month": now.UTC().Format("2006-01"), "Rows": out, "Total": total,
		"MonthlyCap": p.MonthlyCapUSD, "PerRepoCap": p.PerRepoCapUSD, "ExhaustedUntil": exhausted})
}

func since(now, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	default:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05Z")
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// prettyJSON indents s for a <pre>, or returns it as it is when it is not
// JSON. html/template escapes it either way.
func prettyJSON(s string) string {
	var buf bytes.Buffer
	if json.Indent(&buf, []byte(s), "", "  ") != nil {
		return s
	}
	return buf.String()
}
