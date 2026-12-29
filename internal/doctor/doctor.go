// Package doctor answers one question about a GitHub repo: is it safe and
// ready for chuck and its builders? (#96) It only reads. Every check is a
// row, pass or miss, with who can fix a miss; a read that cannot decide a
// workflow question says "review", never "pass".
//
// The package does I/O only through a Reader, so `chuck repo doctor` reads
// through `gh` (the person's login), the dashboard and `chuck repo add` with
// their chuck-setup sign-in (ReadAll, #140), chuck's server with its App's
// token before it assigns work (Options.Server, #168), and every check is a
// table test on canned API answers.
package doctor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/showmethebots/chuck/internal/config"
)

// Row statuses. Review is a row a static read could not decide: it is
// never a pass, and a person looks at it. NotChecked is only ever chuck's
// server's (Options.Server): its App has no permission to read the answer.
const (
	Pass       = "pass"
	Miss       = "miss"
	Review     = "review"
	NotChecked = "not checked"
)

// Who can fix a miss.
const (
	FixAdmin    = "repo admin"
	FixWriter   = "anyone with write access (a pull request)"
	FixBuilder  = "the builder App's owner"
	FixOperator = "chuck's operator"
)

// githubActionsAppID is the integration id GitHub Actions reports as the
// source of a check run.
const githubActionsAppID = 15368

// adminRoleID is GitHub's repository admin role.
const adminRoleID = 5

// LoopContext is the commit status the chuck-gated merge gate requires.
const LoopContext = "chuck/loop"

// Gate is which merge gate the default branch is held to.
type Gate string

const (
	// GateAuto holds the repo to chuck-gated when it requires chuck/loop,
	// and to owner-reviewed otherwise.
	GateAuto Gate = ""
	// GateOwner is one approval of the last push, from the code owner.
	GateOwner Gate = "owner-reviewed"
	// GateChuck is chuck/loop required with chuck's App as its source, and
	// CODEOWNERS over the paths chuck never merges by itself.
	GateChuck Gate = "chuck-gated"
)

// Reader reads GitHub's REST API. Get returns the body of a GET on path
// (starting with "/"); a non-2xx answer is a *StatusError.
type Reader interface {
	Get(ctx context.Context, path string) ([]byte, error)
}

// StatusError is a non-2xx answer from GitHub.
type StatusError struct {
	Status int
	Path   string
	// NoPermission is set by a Reader that knows GitHub refused the read
	// because the token lacks the permission, and for no other reason (a
	// rate limit is a 403 too). Only Options.Server reads it.
	NoPermission bool
}

func (e *StatusError) Error() string { return fmt.Sprintf("GET %s: HTTP %d", e.Path, e.Status) }

func isNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == 404
}

// Options says what ready means for this repo. Nothing in it is specific
// to one owner.
type Options struct {
	Owner, Repo string
	// CodeOwner is the GitHub login CODEOWNERS must name.
	CodeOwner string
	Gate      Gate
	// ChuckAppID is the App chuck/loop must come from (chuck-gated).
	ChuckAppID int64
	// Chuck is config/chuck.yaml, for the builders a loop.json names. Nil
	// leaves those rows as misses.
	Chuck *config.Chuck
	// Server is set when chuck's server reads with its App's token (#168).
	// That App never holds Secrets, Environments or Administration, so what
	// only those can read is NotChecked instead of a miss: the secrets, the
	// repo's default token scope and a ruleset's bypass list. Every other
	// read it is refused, and every read that fails some other way, is still
	// a miss.
	Server bool
}

// Row is one check.
type Row struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Fixer is who can fix a miss or settle a review.
	Fixer string `json:"fixer,omitempty"`
}

// Report.Loop: what became of the repo's loop.json.
const (
	LoopMissing = "missing"
	LoopInvalid = "invalid"
	LoopUnread  = "unread"
	LoopParsed  = "parsed"
)

// Report is every row of one run.
type Report struct {
	Repo string `json:"repo"`
	Rows []Row  `json:"rows"`
	// Loop is one of the Loop constants, "" when the repo itself could not
	// be read; Builders is what a parsed loop.json names.
	Loop     string   `json:"loop,omitempty"`
	Builders []string `json:"builders,omitempty"`
}

// Misses is the number of rows that missed. Zero is the exit code's zero.
func (r *Report) Misses() int { return r.count(Miss) }

// Reviews is the number of rows a person still has to look at.
func (r *Report) Reviews() int { return r.count(Review) }

func (r *Report) count(status string) int {
	n := 0
	for _, row := range r.Rows {
		if row.Status == status {
			n++
		}
	}
	return n
}

// Ready is true only when every row passed. The server's gate is Misses:
// a row to review, or one its App cannot read, holds no work (#168).
func (r *Report) Ready() bool { return r.Misses() == 0 && r.Reviews() == 0 && r.count(NotChecked) == 0 }

// Text writes the report as a table.
func (r *Report) Text(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "CHECK\tSTATUS\tDETAIL\n")
	for _, row := range r.Rows {
		d := row.Detail
		if row.Status != Pass && row.Fixer != "" {
			d += " [fix: " + row.Fixer + "]"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", row.Check, row.Status, d)
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(w, "\n%s: %d miss, %d to review\n", r.Repo, r.Misses(), r.Reviews())
}

type run struct {
	ctx  context.Context
	rd   Reader
	opt  Options
	rep  *Report
	repo struct {
		DefaultBranch string `json:"default_branch"`
		Owner         struct {
			Type string `json:"type"`
		} `json:"owner"`
	}
	loop     *config.Loop
	sets     []ruleset
	setsOK   bool
	files    map[string]fileRead
	gate     Gate
	lanes    []string
	builders []config.Builder
}

type fileRead struct {
	data  []byte
	found bool
	err   error
}

func (r *run) add(check, status, detail, fixer string) {
	r.rep.Rows = append(r.rep.Rows, Row{Check: check, Status: status, Detail: detail, Fixer: fixer})
}

func (r *run) pass(check, detail string) { r.add(check, Pass, detail, "") }
func (r *run) miss(check, detail, fixer string) {
	r.add(check, Miss, detail, fixer)
}

// refused says whether err is GitHub refusing chuck's server a read its App
// has no permission for.
func (r *run) refused(err error) bool {
	var se *StatusError
	return r.opt.Server && errors.As(err, &se) && se.NoPermission
}

// unread is the row for a read that needs a permission chuck's App never
// holds and that failed.
func (r *run) unread(check, what string, err error, fixer string) {
	if r.refused(err) {
		r.add(check, NotChecked, "chuck's App has no permission to read "+what, fixer)
		return
	}
	r.miss(check, readErr(what, err), fixer)
}

// hiddenBypass is the row for rulesets whose bypass list GitHub leaves out.
func (r *run) hiddenBypass(check string, rulesets []string) {
	status := Review
	if r.opt.Server {
		status = NotChecked
	}
	r.add(check, status, "GitHub hides the bypass list from a caller without write access to the ruleset: "+strings.Join(rulesets, ", "), FixAdmin)
}

// readErr is a row's detail for a read that failed.
func readErr(what string, err error) string {
	var se *StatusError
	if errors.As(err, &se) {
		return fmt.Sprintf("could not read %s (HTTP %d)", what, se.Status)
	}
	return "could not read " + what
}

func (r *run) path(format string, a ...any) string {
	return "/repos/" + url.PathEscape(r.opt.Owner) + "/" + url.PathEscape(r.opt.Repo) + fmt.Sprintf(format, a...)
}

// file reads a file at the default branch, once.
func (r *run) file(path string) fileRead {
	if f, ok := r.files[path]; ok {
		return f
	}
	var f fileRead
	b, err := r.rd.Get(r.ctx, r.path("/contents/%s?ref=%s", escapePath(path), url.QueryEscape(r.repo.DefaultBranch)))
	switch {
	case isNotFound(err):
	case err != nil:
		f.err = err
	default:
		var c struct {
			Type     string `json:"type"`
			Encoding string `json:"encoding"`
			Content  string `json:"content"`
		}
		if err := json.Unmarshal(b, &c); err != nil || c.Type != "file" || c.Encoding != "base64" {
			f.err = errors.New("unexpected contents answer")
			break
		}
		data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(c.Content, "\n", ""))
		if err != nil {
			f.err = err
			break
		}
		f.data, f.found = data, true
	}
	if r.files == nil {
		r.files = map[string]fileRead{}
	}
	r.files[path] = f
	return f
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// Run reads the repo and returns every row. It never returns an error:
// what it cannot read is a miss.
func Run(ctx context.Context, rd Reader, opt Options) *Report {
	r := &run{ctx: ctx, rd: rd, opt: opt, rep: &Report{Repo: opt.Owner + "/" + opt.Repo}}
	b, err := rd.Get(ctx, r.path(""))
	if err == nil {
		err = json.Unmarshal(b, &r.repo)
	}
	if err != nil || r.repo.DefaultBranch == "" {
		r.miss("repo", readErr("the repo", err), FixAdmin)
		return r.rep
	}
	r.pass("repo", "default branch "+r.repo.DefaultBranch)

	// loop.json first: its builders give the lanes, its risk paths the
	// CODEOWNERS the chuck-gated gate needs.
	r.checkLoop()
	r.readRulesets()
	r.checkMergeGate()
	r.checkRequiredChecks()
	r.checkLocks()
	r.checkCodeowners()
	r.checkSecrets()
	r.checkWorkflows()
	r.checkBuilders()
	return r.rep
}
