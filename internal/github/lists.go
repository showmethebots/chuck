package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxPages bounds every paginated read at 5000 entries, so a runaway list
// cannot hold the loop. A list that reaches it is an error, never a
// silently partial answer.
const maxPages = 50

// pages reads 100-entry pages until a short one.
func pages[T any](fetch func(page int) ([]T, error)) ([]T, error) {
	var all []T
	for page := 1; page <= maxPages; page++ {
		got, err := fetch(page)
		if err != nil {
			return nil, err
		}
		all = append(all, got...)
		if len(got) < 100 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("more than %d entries; refusing a partial list", maxPages*100)
}

// CheckRun is one check run on a commit.
type CheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued, in_progress, completed
	Conclusion string `json:"conclusion"` // success, failure, neutral, cancelled, skipped, timed_out, action_required, stale
	App        struct {
		ID int64 `json:"id"`
	} `json:"app"`
}

// CheckRuns lists every check run on sha. GitHub lists runs by commit, not
// by PR: a fork PR at the same sha adds its runs here too.
func (c *Client) CheckRuns(ctx context.Context, sha string) ([]CheckRun, error) {
	return pages(func(page int) ([]CheckRun, error) {
		var out struct {
			CheckRuns []CheckRun `json:"check_runs"`
		}
		err := c.call(ctx, http.MethodGet, c.repoPath("/commits/%s/check-runs?per_page=100&page=%d", url.PathEscape(sha), page), nil, &out)
		return out.CheckRuns, err
	})
}

// Status is one commit status. Creator is who set it: only statuses chuck's
// App set are read as chuck/loop.
type Status struct {
	State   string `json:"state"` // error, failure, pending, success
	Context string `json:"context"`
	Creator User   `json:"creator"`
}

// Statuses lists sha's commit statuses, newest first.
func (c *Client) Statuses(ctx context.Context, sha string) ([]Status, error) {
	return pages(func(page int) ([]Status, error) {
		var out []Status
		err := c.call(ctx, http.MethodGet, c.repoPath("/commits/%s/statuses?per_page=100&page=%d", url.PathEscape(sha), page), nil, &out)
		return out, err
	})
}

// SubIssues lists the numbers of an issue's sub-issues.
func (c *Client) SubIssues(ctx context.Context, number int) ([]int, error) {
	issues, err := pages(func(page int) ([]Issue, error) {
		var out []Issue
		err := c.call(ctx, http.MethodGet, c.repoPath("/issues/%d/sub_issues?per_page=100&page=%d", number, page), nil, &out)
		return out, err
	})
	if err != nil {
		return nil, err
	}
	ns := make([]int, 0, len(issues))
	for _, is := range issues {
		ns = append(ns, is.Number)
	}
	return ns, nil
}

// IssueEvent is one entry of an issue's or PR's timeline of events.
type IssueEvent struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"` // labeled, unlabeled, ...
	Actor     User      `json:"actor"`
	CreatedAt time.Time `json:"created_at"`
	Label     struct {
		Name string `json:"name"`
	} `json:"label"`
}

// IssueEvents lists an issue's or PR's events, oldest first.
func (c *Client) IssueEvents(ctx context.Context, number int) ([]IssueEvent, error) {
	return pages(func(page int) ([]IssueEvent, error) {
		var out []IssueEvent
		err := c.call(ctx, http.MethodGet, c.repoPath("/issues/%d/events?per_page=100&page=%d", number, page), nil, &out)
		return out, err
	})
}

// Review is one PR review.
type Review struct {
	SubmittedAt time.Time `json:"submitted_at"`
	ID          int64     `json:"id"`
	User        User      `json:"user"`
	State       string    `json:"state"` // APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED, PENDING
	CommitID    string    `json:"commit_id"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
}

// Reviews lists a PR's reviews, oldest first.
func (c *Client) Reviews(ctx context.Context, number int) ([]Review, error) {
	return pages(func(page int) ([]Review, error) {
		var out []Review
		err := c.call(ctx, http.MethodGet, c.repoPath("/pulls/%d/reviews?per_page=100&page=%d", number, page), nil, &out)
		return out, err
	})
}

// ReviewComment is one inline comment on a PR's diff, with its author.
type ReviewComment struct {
	ID       int64  `json:"id"`
	HTMLURL  string `json:"html_url"`
	Body     string `json:"body"`
	Path     string `json:"path"`
	CommitID string `json:"commit_id"`
	User     User   `json:"user"`
}

// ReviewComments lists a PR's inline review comments, oldest first.
func (c *Client) ReviewComments(ctx context.Context, number int) ([]ReviewComment, error) {
	return pages(func(page int) ([]ReviewComment, error) {
		var out []ReviewComment
		err := c.call(ctx, http.MethodGet, c.repoPath("/pulls/%d/comments?per_page=100&page=%d", number, page), nil, &out)
		return out, err
	})
}

// WorkflowRun is one Actions run, with what the loop checks about where it
// came from.
type WorkflowRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Path       string `json:"path"` // .github/workflows/deploy-dev.yml
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	// DisplayTitle is the run's run-name. A dispatched run's head_sha is
	// the branch tip when it was dispatched, not the sha it deploys, so
	// the deploy workflow names that sha in its run-name.
	DisplayTitle   string    `json:"display_title"`
	CreatedAt      time.Time `json:"created_at"`
	HeadRepository struct {
		ID int64 `json:"id"`
	} `json:"head_repository"`
	Repository struct {
		ID int64 `json:"id"`
	} `json:"repository"`
}

// WorkflowRuns lists the Actions runs for a head sha.
func (c *Client) WorkflowRuns(ctx context.Context, headSHA string) ([]WorkflowRun, error) {
	return pages(func(page int) ([]WorkflowRun, error) {
		var out struct {
			WorkflowRuns []WorkflowRun `json:"workflow_runs"`
		}
		err := c.call(ctx, http.MethodGet, c.repoPath("/actions/runs?head_sha=%s&per_page=100&page=%d", url.QueryEscape(headSHA), page), nil, &out)
		return out.WorkflowRuns, err
	})
}

// DispatchRuns lists a workflow's workflow_dispatch runs created at or
// after since, newest first. workflow is the file name, as a dispatch
// names it.
func (c *Client) DispatchRuns(ctx context.Context, workflow string, since time.Time) ([]WorkflowRun, error) {
	created := url.QueryEscape(">=" + since.UTC().Format(time.RFC3339))
	return pages(func(page int) ([]WorkflowRun, error) {
		var out struct {
			WorkflowRuns []WorkflowRun `json:"workflow_runs"`
		}
		err := c.call(ctx, http.MethodGet, c.repoPath("/actions/workflows/%s/runs?event=workflow_dispatch&created=%s&per_page=100&page=%d",
			url.PathEscape(workflow), created, page), nil, &out)
		return out.WorkflowRuns, err
	})
}

// OpenIssuesWithLabel lists open issues and PRs carrying label.
func (c *Client) OpenIssuesWithLabel(ctx context.Context, label string) ([]Issue, error) {
	return pages(func(page int) ([]Issue, error) {
		var out []Issue
		err := c.call(ctx, http.MethodGet, c.repoPath("/issues?state=open&labels=%s&per_page=100&page=%d", url.QueryEscape(label), page), nil, &out)
		return out, err
	})
}

// OpenIssuesPage is how many issues OpenIssues reads: one page, newest
// first, so a repo with a long backlog costs one call.
const OpenIssuesPage = 100

// OpenIssues lists the newest open issues, PRs left out, from one page of
// OpenIssuesPage. more reports that the page was full, so there may be
// older open issues it did not read.
func (c *Client) OpenIssues(ctx context.Context) (issues []Issue, more bool, err error) {
	var out []Issue
	err = c.call(ctx, http.MethodGet, c.repoPath("/issues?state=open&sort=created&direction=desc&per_page=%d&page=1", OpenIssuesPage), nil, &out)
	if err != nil {
		return nil, false, err
	}
	for _, is := range out {
		if is.PullRequest == nil {
			issues = append(issues, is)
		}
	}
	return issues, len(out) == OpenIssuesPage, nil
}

// UserByID reads a GitHub account by its numeric id, for mentioning a
// human chuck knows only by id.
func (c *Client) UserByID(ctx context.Context, id int64) (User, error) {
	var u User
	err := c.call(ctx, http.MethodGet, fmt.Sprintf("/user/%d", id), nil, &u)
	return u, err
}

// Installation is one installation of the App.
type Installation struct {
	ID      int64 `json:"id"`
	Account User  `json:"account"`
}

// Installations lists the App's installations.
func (a *App) Installations(ctx context.Context) ([]Installation, error) {
	return pages(func(page int) ([]Installation, error) {
		jwt, err := a.JWT()
		if err != nil {
			return nil, err
		}
		var out []Installation
		err = a.do(ctx, "Bearer "+jwt, http.MethodGet, fmt.Sprintf("/app/installations?per_page=100&page=%d", page), nil, &out)
		return out, err
	})
}

// Repository is one repository an installation can reach.
type Repository struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	Owner         User   `json:"owner"`
	DefaultBranch string `json:"default_branch"`
	Archived      bool   `json:"archived"`
}

// discoveryPermissions is the token that lists an installation's
// repositories. It is the one token not scoped to a repository, since its
// job is to find them, so it carries metadata read and nothing else.
var discoveryPermissions = Permissions{"metadata": "read"}

// InstallationRepos lists every repository an installation can reach.
func (a *App) InstallationRepos(ctx context.Context, installationID int64) ([]Repository, error) {
	tok, err := a.mintAll(ctx, installationID, discoveryPermissions)
	if err != nil {
		return nil, err
	}
	return pages(func(page int) ([]Repository, error) {
		var out struct {
			Repositories []Repository `json:"repositories"`
		}
		err := a.do(ctx, "token "+tok.Value, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), nil, &out)
		return out.Repositories, err
	})
}

// mintAll mints a token for every repository the installation reaches. It
// accepts only discoveryPermissions, so no write token is ever unscoped.
func (a *App) mintAll(ctx context.Context, installationID int64, perms Permissions) (Token, error) {
	if perms.key() != discoveryPermissions.key() {
		return Token{}, errors.New("github app: an unscoped token may carry metadata read only")
	}
	jwt, err := a.JWT()
	if err != nil {
		return Token{}, err
	}
	var t Token
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installationID)
	if err := a.do(ctx, "Bearer "+jwt, http.MethodPost, path, []byte(`{"permissions":{"metadata":"read"}}`), &t); err != nil {
		return Token{}, fmt.Errorf("mint discovery token: %w", err)
	}
	for k, v := range t.Permissions {
		if k != "metadata" || v != "read" {
			return Token{}, fmt.Errorf("mint discovery token: GitHub granted %s:%s, not metadata read only", k, v)
		}
	}
	return t, nil
}

// Bot is the App's bot account: the author of chuck's own comments and
// statuses.
func (a *App) Bot(ctx context.Context) (User, error) {
	jwt, err := a.JWT()
	if err != nil {
		return User{}, err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if err := a.do(ctx, "Bearer "+jwt, http.MethodGet, "/app", nil, &app); err != nil {
		return User{}, err
	}
	seg, err := segment(app.Slug)
	if err != nil || strings.ContainsAny(app.Slug, "/[]") {
		return User{}, fmt.Errorf("github app: slug %q", app.Slug)
	}
	// /users/{slug}[bot] is public and needs no token; the App's JWT is not
	// accepted there, so it goes without one.
	var u User
	if err := a.do(ctx, "", http.MethodGet, "/users/"+seg+"%5Bbot%5D", nil, &u); err != nil {
		return User{}, err
	}
	if u.ID <= 0 || u.Type != "Bot" {
		return User{}, fmt.Errorf("github app: %s[bot] is not a bot account", app.Slug)
	}
	return u, nil
}

// AppInfo is a GitHub App as its public endpoint shows it.
type AppInfo struct {
	ID          int64             `json:"id"`
	Slug        string            `json:"slug"`
	Permissions map[string]string `json:"permissions"`
}

// AppBySlug reads an App by its slug, for the builder permission check
// (#73). With no token GitHub answers 404 for a private App; chuck reads it
// with an installation token of its own org, which sees it (#95).
func (c *Client) AppBySlug(ctx context.Context, slug string) (AppInfo, error) {
	var a AppInfo
	s, err := segment(slug)
	if err != nil {
		return a, err
	}
	err = c.call(ctx, http.MethodGet, "/apps/"+s, nil, &a)
	return a, err
}
