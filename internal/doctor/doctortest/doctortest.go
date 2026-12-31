// Package doctortest is GitHub's answers for a repo every doctor check
// passes on, for tests of what runs doctor. Only tests import it.
package doctortest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// CodeOwner is the login the repo's CODEOWNERS names.
const CodeOwner = "code-owner"

// Repo is one repo's answers, by GET path; any other path is a 404. The
// repo is owner-reviewed, its default branch is main, and its rulesets
// leave each builder's lane open. loop.json is left to the caller (File),
// and so are the builders' Apps (App).
type Repo struct {
	Name    string // owner/repo
	Answers map[string]string
}

// Passing is a repo whose builders push under lanes ("tinker/").
func Passing(name string, lanes ...string) *Repo {
	r := &Repo{Name: name, Answers: map[string]string{}}
	open := []string{`"~DEFAULT_BRANCH"`}
	for _, l := range lanes {
		open = append(open, fmt.Sprintf("%q, %q", "refs/heads/"+l+"**", "refs/heads/"+l+"**/*"))
	}
	r.set("", `{"default_branch":"main","owner":{"type":"Organization"}}`)
	r.set("/rulesets?includes_parents=true&per_page=100", `[{"id":1},{"id":2},{"id":3}]`)
	r.set("/rulesets/1?includes_parents=true", `{"id":1,"name":"main","target":"branch","enforcement":"active",
		"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"],"exclude":[]}},
		"rules":[{"type":"deletion"},{"type":"non_fast_forward"},
			{"type":"pull_request","parameters":{"required_approving_review_count":1,"dismiss_stale_reviews_on_push":true,
				"require_code_owner_review":true,"require_last_push_approval":true}},
			{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"test","integration_id":15368}]}}]}`)
	r.set("/rulesets/2?includes_parents=true", `{"id":2,"name":"locks","target":"branch","enforcement":"active",
		"conditions":{"ref_name":{"include":["~ALL"],"exclude":[`+strings.Join(open, ",")+`]}},
		"rules":[{"type":"creation"},{"type":"update"}]}`)
	r.set("/rulesets/3?includes_parents=true", `{"id":3,"name":"tags","target":"tag","enforcement":"active",
		"conditions":{"ref_name":{"include":["~ALL"],"exclude":[]}},
		"rules":[{"type":"creation"},{"type":"update"},{"type":"deletion"}]}`)
	r.set("/codeowners/errors?ref=main", `{"errors":[]}`)
	r.set("/contents/.github/workflows?ref=main", `[{"path":".github/workflows/ci.yml","type":"file"}]`)
	r.File(".github/workflows/ci.yml", CI)
	r.File(".github/CODEOWNERS", "* @"+CodeOwner+"\n")
	return r
}

// CI is the repo's one workflow.
const CI = `name: ci
on:
  pull_request:
permissions:
  contents: read
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: make test
`

// Path is a path under the repo, as doctor asks for it.
func (r *Repo) Path(rest string) string { return "/repos/" + r.Name + rest }

func (r *Repo) set(rest, body string) { r.Answers[r.Path(rest)] = body }

// File puts a file on the default branch.
func (r *Repo) File(path, content string) {
	b, _ := json.Marshal(map[string]string{"type": "file", "encoding": "base64",
		"content": base64.StdEncoding.EncodeToString([]byte(content))})
	r.set("/contents/"+path+"?ref=main", string(b))
}

// App is a builder's App and its bot user, holding nothing refused.
func (r *Repo) App(appID, botID int64, slug string) {
	r.Answers[fmt.Sprintf("/user/%d", botID)] = fmt.Sprintf(`{"id":%d,"login":"%s[bot]"}`, botID, slug)
	r.Answers["/apps/"+slug] = fmt.Sprintf(`{"id":%d,"slug":%q,"permissions":{"contents":"write","pull_requests":"write"}}`, appID, slug)
}
