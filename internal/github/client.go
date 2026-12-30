package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Client makes chuck's own calls on one repository, with a token scoped
// to that repository and ChuckPermissions.
type Client struct {
	App            *App
	InstallationID int64
	Owner, Repo    string
}

// StatusContext is the commit status the default-branch ruleset requires.
const StatusContext = "chuck/loop"

// verdictMarker opens the hidden marker on chuck's comments. chuck never
// reads it back; it is for the audit trail on GitHub.
const verdictMarker = "<!-- loop-verdict "

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	tok, err := c.App.token(ctx, c.InstallationID, c.Repo, ChuckPermissions)
	if err != nil {
		return err
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	return c.App.do(ctx, "token "+tok, method, path, body, out)
}

// segment escapes one path segment, refusing ones a server could
// normalize away ("", ".", "..").
func segment(s string) (string, error) {
	if s == "" || s == "." || s == ".." {
		return "", fmt.Errorf("path segment %q", s)
	}
	return url.PathEscape(s), nil
}

// Get is the raw body of a GET on path (which starts with "/"), for
// doctor's reads before chuck assigns work (#168). The token is chuck's own.
func (c *Client) Get(ctx context.Context, path string) ([]byte, error) {
	var raw json.RawMessage
	if err := c.call(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (c *Client) repoPath(format string, a ...any) string {
	return "/repos/" + url.PathEscape(c.Owner) + "/" + url.PathEscape(c.Repo) + fmt.Sprintf(format, a...)
}

// AddLabel adds a label to an issue or PR.
func (c *Client) AddLabel(ctx context.Context, number int, label string) error {
	return c.call(ctx, http.MethodPost, c.repoPath("/issues/%d/labels", number),
		map[string][]string{"labels": {label}}, nil)
}

// CreateIssue opens an issue carrying labels and returns it. It is not
// safe to run twice: a caller that may retry looks for its own marker in
// the body first.
func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string) (Issue, error) {
	var out Issue
	err := c.call(ctx, http.MethodPost, c.repoPath("/issues"),
		map[string]any{"title": title, "body": body, "labels": labels}, &out)
	return out, err
}

// RemoveLabel removes a label; one that is not there is not an error.
func (c *Client) RemoveLabel(ctx context.Context, number int, label string) error {
	seg, err := segment(label)
	if err != nil {
		return err
	}
	err = c.call(ctx, http.MethodDelete, c.repoPath("/issues/%d/labels/%s", number, seg), nil, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Comment posts a comment ending in the hidden loop-verdict marker. The
// marker names what posted it, such as "run=12 stage=review".
func (c *Client) Comment(ctx context.Context, number int, body, marker string) (string, error) {
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	err := c.call(ctx, http.MethodPost, c.repoPath("/issues/%d/comments", number),
		map[string]string{"body": strings.TrimRight(body, "\n") + "\n\n" + MarkerText(marker)}, &out)
	return out.HTMLURL, err
}

// MarkerText is the hidden marker Comment appends for marker, so a caller
// can tell whether a comment it may have posted is already there.
func MarkerText(marker string) string {
	return verdictMarker + strings.ReplaceAll(marker, "--", "") + " -->"
}

// SetStatus sets the chuck/loop commit status on sha.
func (c *Client) SetStatus(ctx context.Context, sha, state, description, targetURL string) error {
	switch state {
	case "pending", "success", "failure", "error":
	default:
		return fmt.Errorf("commit status state %q", state)
	}
	if len(description) > 140 {
		description = description[:140]
	}
	in := map[string]string{"state": state, "context": StatusContext, "description": description}
	if targetURL != "" {
		in["target_url"] = targetURL
	}
	return c.call(ctx, http.MethodPost, c.repoPath("/statuses/%s", url.PathEscape(sha)), in, nil)
}

// PR is what chuck reads of a pull request.
type PR struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	NodeID    string    `json:"node_id"`
	State     string    `json:"state"`
	Merged    bool      `json:"merged"`
	MergeSHA  string    `json:"merge_commit_sha"`
	MergedAt  time.Time `json:"merged_at"` // zero until it merges
	Body      string    `json:"body"`
	User      User      `json:"user"`
	Draft     bool      `json:"draft"`
	AutoMerge *struct{} `json:"auto_merge"` // null when auto-merge is off
	// Mergeable is null while GitHub is still working it out (it computes
	// it lazily, after a read), so nil means unknown, never a conflict.
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
	// The size of the change, shown on the dashboard (#185); display only.
	Additions    int `json:"additions"`
	Deletions    int `json:"deletions"`
	ChangedFiles int `json:"changed_files"`
	Commits      int `json:"commits"`
	Head         struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
		// Repo is nil when the head repository was deleted.
		Repo *RepoRef `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		// SHA is the base branch's head as GitHub last computed it; the
		// powers check compares the head with it to find the merge base
		// (#196).
		SHA  string   `json:"sha"`
		Repo *RepoRef `json:"repo"`
	} `json:"base"`
}

// Conflicted reports whether GitHub says the PR cannot merge because it
// conflicts with its base: mergeable false and mergeable_state "dirty".
// Unknown (null) is not a conflict, and neither is blocked, behind or
// unstable, which a merge of the base would not fix.
func (pr PR) Conflicted() bool {
	return pr.Mergeable != nil && !*pr.Mergeable && pr.MergeableState == "dirty"
}

// RepoRef is the repository a PR's head or base lives in.
type RepoRef struct {
	ID int64 `json:"id"`
}

// User is a GitHub account. ID is the identity; logins can change.
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

// PullRequest reads one PR.
func (c *Client) PullRequest(ctx context.Context, number int) (PR, error) {
	var pr PR
	err := c.call(ctx, http.MethodGet, c.repoPath("/pulls/%d", number), nil, &pr)
	return pr, err
}

// File is one file a PR changes. PreviousName is set on a rename, so a
// file moved out of a risk path still counts as touching it.
type File struct {
	Name         string `json:"filename"`
	PreviousName string `json:"previous_filename"`
	Status       string `json:"status"`
	// Patch is the file's unified diff, "" when GitHub shows none (a
	// binary file, or one too large). Only the powers check reads it.
	Patch string `json:"patch"`
	// Changes counts the lines added and removed, also with no Patch.
	Changes int `json:"changes"`
}

// ErrTooManyFiles is a PR whose file list GitHub truncates at 3000.
var ErrTooManyFiles = errors.New("PR changes 3000 files or more; GitHub lists no more")

// PRFiles lists every file a PR changes, following pages. GitHub stops at
// 3000 files; a PR that reaches that is reported as ErrTooManyFiles rather
// than judged on a partial list.
func (c *Client) PRFiles(ctx context.Context, number int) ([]File, error) {
	var all []File
	for page := 1; ; page++ {
		var files []File
		if err := c.call(ctx, http.MethodGet, c.repoPath("/pulls/%d/files?per_page=100&page=%d", number, page), nil, &files); err != nil {
			return nil, err
		}
		all = append(all, files...)
		if len(files) < 100 {
			return all, nil
		}
		if len(all) >= 3000 {
			return nil, fmt.Errorf("PR #%d: %w", number, ErrTooManyFiles)
		}
	}
}

// Issue is what chuck reads of an issue.
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	User   User   `json:"user"`
	// ParentIssueURL is the API URL of the issue this one is a sub-issue
	// of, or "".
	ParentIssueURL string `json:"parent_issue_url"`
	// RepositoryURL is the API URL of the issue's repo: a sub-issue may be
	// in another one of the same owner.
	RepositoryURL string `json:"repository_url"`
	Labels        []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

// GetIssue reads one issue.
func (c *Client) GetIssue(ctx context.Context, number int) (Issue, error) {
	var is Issue
	err := c.call(ctx, http.MethodGet, c.repoPath("/issues/%d", number), nil, &is)
	return is, err
}

// IssueComment is one comment, with its author.
type IssueComment struct {
	ID        int64     `json:"id"`
	HTMLURL   string    `json:"html_url"`
	Body      string    `json:"body"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// IssueComments lists an issue's or PR's comments, oldest first.
func (c *Client) IssueComments(ctx context.Context, number int) ([]IssueComment, error) {
	var all []IssueComment
	for page := 1; ; page++ {
		var cs []IssueComment
		if err := c.call(ctx, http.MethodGet, c.repoPath("/issues/%d/comments?per_page=100&page=%d", number, page), nil, &cs); err != nil {
			return nil, err
		}
		all = append(all, cs...)
		if len(cs) < 100 {
			return all, nil
		}
	}
}

// DispatchWorkflow runs a workflow_dispatch workflow on ref.
func (c *Client) DispatchWorkflow(ctx context.Context, workflow, ref string, inputs map[string]string) error {
	in := map[string]any{"ref": ref}
	if len(inputs) > 0 {
		in["inputs"] = inputs
	}
	return c.call(ctx, http.MethodPost, c.repoPath("/actions/workflows/%s/dispatches", url.PathEscape(workflow)), in, nil)
}

// Merge merges a PR, but only if its head is still sha: GitHub refuses
// with 409 if it moved.
func (c *Client) Merge(ctx context.Context, number int, sha, method string) error {
	return c.call(ctx, http.MethodPut, c.repoPath("/pulls/%d/merge", number),
		map[string]string{"sha": sha, "merge_method": strings.ToLower(method)}, nil)
}

// ErrAutoMergeRefused is GitHub declining auto-merge, which it does when
// the PR can merge right now ("clean status").
var ErrAutoMergeRefused = errors.New("github refused auto-merge")

// EnableAutoMerge asks GitHub to merge the PR once its checks pass. method
// is MERGE, SQUASH or REBASE.
func (c *Client) EnableAutoMerge(ctx context.Context, nodeID, method string) error {
	q := `mutation($id: ID!, $m: PullRequestMergeMethod!) {
  enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: $m}) { clientMutationId }
}`
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.call(ctx, http.MethodPost, "/graphql", map[string]any{
		"query": q, "variables": map[string]string{"id": nodeID, "m": strings.ToUpper(method)},
	}, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		msg := out.Errors[0].Message
		if strings.Contains(strings.ToLower(msg), "clean status") {
			return fmt.Errorf("%w: %s", ErrAutoMergeRefused, msg)
		}
		return fmt.Errorf("enable auto-merge: %s", msg)
	}
	return nil
}

// ConvertToDraft turns an open PR back into a draft, so that marking it
// ready for review again is a fresh event. GitHub leaves a PR that is
// already a draft as it is.
func (c *Client) ConvertToDraft(ctx context.Context, nodeID string) error {
	q := `mutation($id: ID!) {
  convertPullRequestToDraft(input: {pullRequestId: $id}) { clientMutationId }
}`
	return c.prMutation(ctx, nodeID, q, "convert to draft")
}

// DisableAutoMerge cancels an outstanding auto-merge request.
func (c *Client) DisableAutoMerge(ctx context.Context, nodeID string) error {
	q := `mutation($id: ID!) {
  disablePullRequestAutoMerge(input: {pullRequestId: $id}) { clientMutationId }
}`
	return c.prMutation(ctx, nodeID, q, "disable auto-merge")
}

func (c *Client) prMutation(ctx context.Context, nodeID, q, action string) error {
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.call(ctx, http.MethodPost, "/graphql", map[string]any{
		"query": q, "variables": map[string]string{"id": nodeID},
	}, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("%s: %s", action, out.Errors[0].Message)
	}
	return nil
}

// AutoMerge enables auto-merge on the PR, or merges it directly at sha when
// GitHub refuses auto-merge because the PR is already mergeable. It
// reports whether it merged.
func (c *Client) AutoMerge(ctx context.Context, pr PR, sha, method string) (merged bool, err error) {
	err = c.EnableAutoMerge(ctx, pr.NodeID, method)
	if errors.Is(err, ErrAutoMergeRefused) {
		if err := c.Merge(ctx, pr.Number, sha, method); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, err
}

// File content is read at a ref and identified by its blob sha, which the
// loop records so a later change to the file is noticed.
type Blob struct {
	SHA     string
	Content []byte
}

// ErrNotFound is a file that does not exist at the ref.
var ErrNotFound = errors.New("not found")

// LoopConfigPath is the per-repo loop config.
const LoopConfigPath = ".claude/loop.json"

// ReadFile reads a file at ref (a branch or sha) with its blob sha.
func (c *Client) ReadFile(ctx context.Context, path, ref string) (Blob, error) {
	return c.readFile(ctx, path, ref, true)
}

func (c *Client) readFile(ctx context.Context, path, ref string, large bool) (Blob, error) {
	var out struct {
		Type     string `json:"type"`
		Path     string `json:"path"`
		SHA      string `json:"sha"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	segs := strings.Split(path, "/")
	for i, s := range segs {
		seg, err := segment(s)
		if err != nil {
			return Blob{}, fmt.Errorf("read %q: %w", path, err)
		}
		segs[i] = seg
	}
	var raw json.RawMessage
	err := c.call(ctx, http.MethodGet, c.repoPath("/contents/%s?ref=%s", strings.Join(segs, "/"), url.QueryEscape(ref)), nil, &raw)
	if IsStatus(err, http.StatusNotFound) {
		return Blob{}, fmt.Errorf("%s at %s: %w", path, ref, ErrNotFound)
	}
	if err != nil {
		return Blob{}, err
	}
	// A directory is answered with a list of its entries.
	if t := strings.TrimSpace(string(raw)); strings.HasPrefix(t, "[") {
		return Blob{}, fmt.Errorf("%s at %s is a directory: %w", path, ref, ErrNotAFile)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Blob{}, fmt.Errorf("%s at %s: %w", path, ref, err)
	}
	if out.Type != "file" {
		return Blob{}, fmt.Errorf("%s at %s is a %s: %w", path, ref, out.Type, ErrNotAFile)
	}
	// For a symlink to a file, GitHub answers with the target's content and
	// path. The loop config must be the file itself, or edits to the
	// target would change it without touching a risk path.
	if out.Path != path {
		return Blob{}, fmt.Errorf("%s at %s resolves to %s; symlinks are not read: %w", path, ref, out.Path, ErrNotAFile)
	}
	// Over 1 MB the contents API returns no content; read the blob itself.
	if out.Encoding != "base64" {
		if !large {
			return Blob{SHA: out.SHA}, fmt.Errorf("%s at %s: %w", path, ref, ErrTooLarge)
		}
		return c.ReadBlob(ctx, out.SHA)
	}
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return Blob{}, fmt.Errorf("%s at %s: %w", path, ref, err)
	}
	return Blob{SHA: out.SHA, Content: b}, nil
}

// shaRe is a full commit sha.
var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ErrNotAFile is a path that is a directory, a submodule or a symlink:
// chuck reads only a plain file, and asking again will not change that.
var ErrNotAFile = errors.New("not a plain file")

// ErrTooLarge is a file over what the contents API returns inline (1 MB).
var ErrTooLarge = errors.New("too large")

// ReadSmallFile is ReadFile for a file chuck reads only when it is small:
// a file the contents API does not return inline is ErrTooLarge (with its
// blob sha), and its blob is never fetched, so a large file costs one
// small response.
func (c *Client) ReadSmallFile(ctx context.Context, path, ref string) (Blob, error) {
	return c.readFile(ctx, path, ref, false)
}

// MergeBase is the commit a PR's patches are against: the merge base of
// base and head, as GitHub's compare finds it.
func (c *Client) MergeBase(ctx context.Context, base, head string) (string, error) {
	var out struct {
		MergeBase struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	// per_page=1 keeps the commit list short; the files list is bounded
	// by the client's response limit.
	if err := c.call(ctx, http.MethodGet, c.repoPath("/compare/%s...%s?per_page=1", url.PathEscape(base), url.PathEscape(head)), nil, &out); err != nil {
		return "", err
	}
	if !shaRe.MatchString(out.MergeBase.SHA) {
		return "", fmt.Errorf("compare %s...%s: no merge base", base, head)
	}
	return out.MergeBase.SHA, nil
}

// ReadBlob reads a blob by its sha.
func (c *Client) ReadBlob(ctx context.Context, sha string) (Blob, error) {
	var out struct {
		SHA      string `json:"sha"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := c.call(ctx, http.MethodGet, c.repoPath("/git/blobs/%s", url.PathEscape(sha)), nil, &out); err != nil {
		return Blob{}, err
	}
	if out.Encoding != "base64" {
		return Blob{}, fmt.Errorf("blob %s: encoding %q", sha, out.Encoding)
	}
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return Blob{}, fmt.Errorf("blob %s: %w", sha, err)
	}
	if out.SHA != sha {
		return Blob{}, fmt.Errorf("blob %s: GitHub returned %s", sha, out.SHA)
	}
	return Blob{SHA: sha, Content: b}, nil
}

// IssueBodyEditedAt is when an issue's body was last edited; zero if never.
func (c *Client) IssueBodyEditedAt(ctx context.Context, number int) (time.Time, error) {
	q := `query($o: String!, $r: String!, $n: Int!) {
  repository(owner: $o, name: $r) { issue(number: $n) { lastEditedAt } }
}`
	var out struct {
		Data struct {
			Repository *struct {
				Issue *struct {
					LastEditedAt *time.Time `json:"lastEditedAt"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.call(ctx, http.MethodPost, "/graphql", map[string]any{
		"query": q, "variables": map[string]any{"o": c.Owner, "r": c.Repo, "n": number},
	}, &out); err != nil {
		return time.Time{}, err
	}
	switch r := out.Data.Repository; {
	case len(out.Errors) > 0:
		return time.Time{}, fmt.Errorf("issue #%d last edit: %s", number, out.Errors[0].Message)
	case r == nil || r.Issue == nil:
		return time.Time{}, fmt.Errorf("issue #%d last edit: not found", number)
	case r.Issue.LastEditedAt == nil:
		return time.Time{}, nil
	default:
		return *r.Issue.LastEditedAt, nil
	}
}
