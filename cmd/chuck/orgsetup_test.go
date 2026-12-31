package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/setupapp"
)

// A plan writes nothing; --apply saves the before-state and writes. Both
// revoke the sign-in.
func TestOrgSetup(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprintf("apply=%v", apply), func(t *testing.T) { testOrgSetup(t, apply, false) })
	}
	t.Run("the plan cannot be printed", func(t *testing.T) { testOrgSetup(t, true, true) })
}

// testOrgSetup plans or applies. With cut the plan cannot be printed, so
// nothing may be applied.
func testOrgSetup(t *testing.T, apply, cut bool) {
	var calls []string
	var retargeted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		var body string
		if r.Method == http.MethodPut || r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/orgs") {
			if r.URL.Path == "/orgs/o/rulesets/1" {
				b, _ := io.ReadAll(r.Body)
				retargeted = strings.TrimSuffix(strings.TrimPrefix(string(b), `{"conditions":`), "}")
			}
			_, _ = w.Write([]byte("{}"))
			return
		}
		switch r.URL.Path {
		case "/login/device/code":
			body = `{"device_code":"d","user_code":"AB-CD","verification_uri":"https://github.com/login/device","expires_in":900,"interval":1}`
		case "/login/oauth/access_token":
			body = `{"access_token":"t"}`
		case "/applications/id/token":
			w.WriteHeader(http.StatusNoContent)
			return
		case "/orgs/o/rulesets":
			body = `[{"id":1,"source_type":"Organization"}]`
		case "/orgs/o/rulesets/1":
			body = `{"id":1,"name":"main","target":"branch","enforcement":"active","conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"],"exclude":[]}},"rules":[{"type":"pull_request","parameters":{"required_approving_review_count":1,"require_code_owner_review":true,"require_last_push_approval":true}}]}`
			if retargeted != "" {
				body = strings.Replace(body, `{"ref_name":{"include":["~DEFAULT_BRANCH"],"exclude":[]}}`, retargeted, 1)
			}
		case "/orgs/o/repos":
			body = `[{"full_name":"o/a","default_branch":"main"}]`
		case "/repos/o/a/rules/branches/main":
			// The retarget is what brings the repo under the ruleset.
			body = `[]`
			if retargeted != "" {
				body = `[{"type":"deletion","ruleset_id":1}]`
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	old := newSetupApp
	defer func() { newSetupApp = old }()
	newSetupApp = func(c config.SetupApp) *setupapp.App {
		return &setupapp.App{ClientID: c.ClientID, ClientSecret: c.ClientSecret, GitHubURL: srv.URL, APIURL: srv.URL,
			Sleep: func(context.Context, time.Duration) error { return nil }}
	}

	oldReader := doctorReader
	defer func() { doctorReader = oldReader }()
	reader := &fakeReader{}
	doctorReader = reader

	env := map[string]string{"CHUCK_SETUP_CLIENT_ID": "id", "CHUCK_SETUP_CLIENT_SECRET": "s"}
	var stdout, stderr strings.Builder
	args := []string{"org-setup", "--chuck-app-id", "99", "o"}
	dir := t.TempDir()
	if apply {
		args = []string{"org-setup", "--chuck-app-id", "99", "--apply", "--code-owner", "me", "--state-dir", dir, "o"}
	}
	out := io.Writer(&stdout)
	if cut {
		out = closedPipe{}
	}
	code := runRepo(context.Background(), args,
		func(k string) string { return env[k] }, "../../config", out, &stderr)
	if cut {
		if code != 1 || !strings.Contains(stderr.String(), "the output was cut off") {
			t.Errorf("exit %d: %s", code, stderr.String())
		}
		apply = false
	}
	// The fake reader answers nothing, so doctor misses on the changed repo.
	want := 0
	if apply {
		want = 1
	}
	if !cut && (code != want || apply != strings.Contains(stderr.String(), "doctor found 1 misses") || apply != (reader.reads > 0)) {
		t.Fatalf("exit %d, %d doctor reads: %s", code, reader.reads, stderr.String())
	}
	saved, _ := filepath.Glob(filepath.Join(dir, "chuck-org-setup-o-*.json"))
	if !cut && (apply != (len(saved) == 1) || apply == strings.Contains(stdout.String(), "Nothing was changed") || !strings.Contains(stderr.String(), "AB-CD")) {
		t.Errorf("stdout %s\nstderr %s", stdout.String(), stderr.String())
	}
	for _, c := range calls {
		if !apply && (strings.HasPrefix(c, "PUT ") || strings.HasPrefix(c, "POST /orgs")) {
			t.Errorf("a plan wrote: %s", c)
		}
	}
	if calls[len(calls)-1] != "DELETE /applications/id/token" {
		t.Errorf("last call %s, want the revoke", calls[len(calls)-1])
	}
}

type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// fakeReader is a doctor.Reader that finds nothing.
type fakeReader struct{ reads int }

func (f *fakeReader) Get(_ context.Context, path string) ([]byte, error) {
	f.reads++
	return nil, &doctor.StatusError{Status: http.StatusNotFound, Path: path}
}

func TestOrgSetupUsage(t *testing.T) {
	for _, args := range [][]string{
		{"org-setup"},
		{"org-setup", "o", "--apply"},
		{"org-setup", "--apply", "o"}, // no --code-owner
	} {
		var out strings.Builder
		if code := runRepo(context.Background(), args, func(string) string { return "" }, "../../config", &out, &out); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
