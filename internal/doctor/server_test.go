package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// serverReader answers as GitHub answers chuck's App: some paths refused
// for want of a permission, some failing in other ways.
type serverReader struct {
	fake
	refused []string
	errs    map[string]error
}

func (s serverReader) Get(ctx context.Context, path string) ([]byte, error) {
	if err := s.errs[path]; err != nil {
		return nil, err
	}
	for _, p := range s.refused {
		if strings.HasPrefix(path, p) {
			return nil, &StatusError{Status: 403, Path: path, NoPermission: true}
		}
	}
	return s.fake.Get(ctx, path)
}

// What chuck's App never has the permission to read.
var appRefused = []string{"/repos/o/r/actions/secrets", "/repos/o/r/actions/organization-secrets", "/repos/o/r/actions/permissions/workflow"}

func hideBypass(f fake) {
	for _, id := range []string{"1", "2", "3"} {
		p := "/repos/o/r/rulesets/" + id + "?includes_parents=true"
		f[p] = strings.NewReplacer(",\n \"bypass_actors\":[]", "", `,"bypass_actors":[]`, "").Replace(f[p])
	}
}

func rowOf(rep *Report, check string) Row {
	for _, r := range rep.Rows {
		if r.Check == check {
			return r
		}
	}
	return Row{Status: "absent"}
}

// #168, AC-5: on the server what its App may not read is "not checked",
// which is neither a pass nor a miss. The CLI's rows stay as they were.
func TestServerNotChecked(t *testing.T) {
	f := good()
	hideBypass(f)
	f.file(".github/workflows/ci.yml", strings.Replace(ciYML, "permissions:\n  contents: read\n", "", 1))
	rd := serverReader{fake: f, refused: appRefused}
	o := opts(t)
	cli := Run(context.Background(), rd, o)
	o.Server = true
	server := Run(context.Background(), rd, o)
	for check, onCLI := range map[string]string{
		"secrets":                          Miss,
		"workflows: token scope":           Miss,
		"default branch: no bypass actors": Review,
		"builder bypass":                   Review,
	} {
		if r := rowOf(server, check); r.Status != NotChecked || r.Detail == "" || r.Fixer == "" {
			t.Errorf("server: %+v; want not checked", r)
		}
		if r := rowOf(cli, check); r.Status != onCLI {
			t.Errorf("CLI: %+v; want %s", r, onCLI)
		}
	}
	if server.Misses() != 0 || server.Ready() {
		t.Errorf("misses %d, ready %v; want none and not ready: %+v", server.Misses(), server.Ready(), server.Rows)
	}
	for _, r := range cli.Rows {
		if r.Status == NotChecked {
			t.Errorf("the CLI says not checked: %+v", r)
		}
	}
}

// #168, AC-6: a read that fails for any other reason is a miss, and so is a
// refusal of a read the App does hold the permission for.
func TestServerFailedReadsMiss(t *testing.T) {
	const wfPerms = "/repos/o/r/actions/permissions/workflow"
	unscoped := strings.Replace(ciYML, "permissions:\n  contents: read\n", "", 1)
	for name, c := range map[string]struct {
		path  string
		err   error
		check string
		says  string
	}{
		"secrets 5xx":               {"/repos/o/r/actions/secrets", &StatusError{Status: 502}, "secrets", "HTTP 502"},
		"secrets rate limited":      {"/repos/o/r/actions/secrets", &StatusError{Status: 403}, "secrets", "HTTP 403"},
		"secrets, no answer":        {"/repos/o/r/actions/secrets", errors.New("timeout"), "secrets", "could not read the repository secrets"},
		"default scope 5xx":         {wfPerms, &StatusError{Status: 500}, "workflows: token scope", "HTTP 500"},
		"default scope, no answer":  {wfPerms, errors.New("timeout"), "workflows: token scope", "could not read the repo's default token scope"},
		"rulesets refused":          {"/repos/o/r/rulesets?includes_parents=true&per_page=100", &StatusError{Status: 403, NoPermission: true}, "rulesets", "HTTP 403"},
		"CODEOWNERS errors refused": {"/repos/o/r/codeowners/errors?ref=main", &StatusError{Status: 403, NoPermission: true}, "CODEOWNERS", "HTTP 403"},
		"loop.json refused":         {"/repos/o/r/contents/.claude/loop.json?ref=main", &StatusError{Status: 403, NoPermission: true}, "loop.json", "HTTP 403"},
	} {
		// A job whose if mentions the ref is a review row when its scope is
		// known to be wide, and still a miss when the read of it failed.
		for job, ci := range map[string]string{
			"plain": unscoped,
			"ref":   strings.Replace(unscoped, "    runs-on:", "    if: github.ref == 'refs/heads/main'\n    runs-on:", 1),
		} {
			t.Run(name+", "+job+" job", func(t *testing.T) {
				f := good()
				f.file(".github/workflows/ci.yml", ci)
				o := opts(t)
				o.Server = true
				rep := Run(context.Background(), serverReader{fake: f, errs: map[string]error{c.path: c.err}}, o)
				if !slices.ContainsFunc(rep.Rows, func(r Row) bool {
					return r.Status == Miss && strings.HasPrefix(r.Check, c.check) && strings.Contains(r.Detail, c.says)
				}) {
					t.Errorf("no %q miss saying %q: %+v", c.check, c.says, rep.Rows)
				}
			})
		}
	}
}

// A real problem is never hidden behind something the App cannot read.
func TestServerMissBesideUnread(t *testing.T) {
	o := opts(t)
	o.Server = true

	// Two jobs: one asks for id-token itself, one uses the unread default.
	f := good()
	f.file(".github/workflows/ci.yml", strings.Replace(ciYML, "permissions:\n  contents: read\njobs:\n",
		"jobs:\n  wide:\n    permissions:\n      id-token: write\n    runs-on: ubuntu-latest\n    steps:\n      - run: make x\n", 1))
	r := rowOf(Run(context.Background(), serverReader{fake: f, refused: appRefused}, o), "workflows: token scope")
	if r.Status != Miss || !strings.Contains(r.Detail, "job wide") || !strings.Contains(r.Detail, "job test") {
		t.Errorf("%+v; want a miss naming both jobs", r)
	}

	// One environment open to every branch, one whose policy is refused.
	f = good()
	f["/repos/o/r/environments?per_page=100"] = `{"environments":[{"name":"open"},{"name":"prod"}]}`
	f["/repos/o/r/environments/open/secrets"] = `{"total_count":1}`
	f["/repos/o/r/environments/open/deployment-branch-policies"] = `{"branch_policies":[]}`
	policy := []string{"/repos/o/r/environments/prod/deployment-branch-policies"}
	if r := rowOf(Run(context.Background(), serverReader{fake: f, refused: policy}, o), "secrets"); r.Status != Miss || !strings.Contains(r.Detail, "open") {
		t.Errorf("%+v; want a miss naming open", r)
	}
	if r := rowOf(Run(context.Background(), serverReader{fake: good(), refused: policy}, o), "secrets"); r.Status != NotChecked || !strings.Contains(r.Detail, "prod") {
		t.Errorf("%+v; want not checked naming prod", r)
	}
}
