package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
)

// noRepo answers every read with a 404 but the repo's own, so doctor
// reports misses without any GitHub.
type noRepo struct{}

func (noRepo) Get(_ context.Context, path string) ([]byte, error) {
	if path == "/repos/o/r" {
		return []byte(`{"default_branch":"main"}`), nil
	}
	return nil, &doctor.StatusError{Status: 404, Path: path}
}

func doctorRun(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	return doctorRunWith(t, noRepo{}, args...)
}

func doctorRunWith(t *testing.T, rd doctor.Reader, args ...string) (code int, out, errOut string) {
	t.Helper()
	old := doctorReader
	doctorReader = rd
	t.Cleanup(func() { doctorReader = old })
	var o, e bytes.Buffer
	code = run(context.Background(), append([]string{"repo", "doctor"}, args...),
		env(map[string]string{"CHUCK_CONFIG_DIR": "../../config"}), &o, &e)
	return code, o.String(), e.String()
}

func TestRepoDoctorExitsNonZeroOnAMiss(t *testing.T) {
	code, out, _ := doctorRun(t, "--code-owner", "clark", "o/r")
	if code != 1 || !strings.Contains(out, "o/r:") || !strings.Contains(out, "miss") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestRepoDoctorJSON(t *testing.T) {
	code, out, _ := doctorRun(t, "--json", "--code-owner", "clark", "o/r")
	var rep doctor.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil || code != 1 || rep.Repo != "o/r" || rep.Misses() == 0 {
		t.Fatalf("exit %d, err %v: %s", code, err, out)
	}
}

// workflowRepo is noRepo with one workflow file.
type workflowRepo struct{ yml string }

func (r workflowRepo) Get(ctx context.Context, path string) ([]byte, error) {
	switch path {
	case "/repos/o/r/contents/.github/workflows?ref=main":
		return []byte(`[{"path":".github/workflows/greet.yml","type":"file"}]`), nil
	case "/repos/o/r/contents/.github/workflows/greet.yml?ref=main":
		return json.Marshal(map[string]string{"type": "file", "encoding": "base64",
			"content": base64.StdEncoding.EncodeToString([]byte(r.yml))})
	}
	return noRepo{}.Get(ctx, path)
}

func TestRepoDoctorNamesTheStepACommentReaches(t *testing.T) {
	yml := "on: commit_comment\npermissions:\n  contents: read\njobs:\n  greet:\n    runs-on: x\n    steps:\n      - run: echo \"${{ github.event.comment.body }}\"\n"
	code, out, _ := doctorRunWith(t, workflowRepo{yml}, "--code-owner", "clark", "o/r")
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "workflows: privileged triggers") {
			if !strings.Contains(line, "miss") || !strings.Contains(line, ".github/workflows/greet.yml: job greet step 1") {
				t.Errorf("the row is %q", line)
			}
			return
		}
	}
	t.Errorf("no row for privileged triggers in:\n%s", out)
}

// ownedRepo is noRepo with a CODEOWNERS that gives every path to one owner.
type ownedRepo struct{ owner string }

func (r ownedRepo) Get(ctx context.Context, path string) ([]byte, error) {
	switch path {
	case "/repos/o/r/contents/.github/CODEOWNERS?ref=main":
		return json.Marshal(map[string]string{"type": "file", "encoding": "base64",
			"content": base64.StdEncoding.EncodeToString([]byte("* @" + r.owner + "\n"))})
	case "/repos/o/r/codeowners/errors?ref=main":
		return []byte(`{"errors":[]}`), nil
	}
	return noRepo{}.Get(ctx, path)
}

func TestRepoDoctorCodeOwner(t *testing.T) {
	cfg, err := config.LoadChuck("../../config")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, owns string
		args       []string
		want       string
	}{
		{"the configured owner by default", cfg.CodeOwner, nil, doctor.Pass},
		{"someone else, by default", "somebody", nil, doctor.Miss},
		{"the flag wins", "somebody", []string{"--code-owner", "somebody"}, doctor.Pass},
		{"the flag wins over a match", cfg.CodeOwner, []string{"--code-owner", "somebody"}, doctor.Miss},
	} {
		_, out, errOut := doctorRunWith(t, ownedRepo{tc.owns}, append(append([]string{"--json"}, tc.args...), "o/r")...)
		var rep doctor.Report
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%s: %v: %s%s", tc.name, err, out, errOut)
		}
		found := false
		for _, c := range rep.Rows {
			if c.Check == "CODEOWNERS owner" {
				found = true
				if c.Status != tc.want {
					t.Errorf("%s: %s, want %s: %s", tc.name, c.Status, tc.want, c.Detail)
				}
			}
		}
		if !found {
			t.Errorf("%s: no CODEOWNERS owner row: %s", tc.name, out)
		}
	}
	// The table, as a person runs it.
	if _, out, _ := doctorRunWith(t, ownedRepo{cfg.CodeOwner}, "o/r"); !strings.Contains(out, "each naming @"+cfg.CodeOwner) {
		t.Errorf("table: %s", out)
	}
}

func TestRepoDoctorHelpNamesTheDefault(t *testing.T) {
	_, _, help := doctorRun(t, "-h")
	_, rest, _ := strings.Cut(help, "-code-owner")
	line, _, _ := strings.Cut(rest, "\n  -")
	if !strings.Contains(line, "default: code_owner in config/chuck.yaml") || strings.Contains(line, "required") {
		t.Errorf("--code-owner help: %q", line)
	}
}

func TestRepoDoctorUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--code-owner", "c"},          // no repo
		{"--code-owner", "c", "o"},     // not owner/name
		{"--code-owner", "c", "o/r/x"}, // too deep
		{"--code-owner", "c", "--gate", "x", "o/r"},
	} {
		if code, _, _ := doctorRun(t, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	var e bytes.Buffer
	if code := run(context.Background(), []string{"repo"}, env(nil), &bytes.Buffer{}, &e); code != 2 {
		t.Errorf("chuck repo: exit %d", code)
	}
}

func TestChuckAppID(t *testing.T) {
	c := &config.Chuck{Apps: []config.App{{Owner: "Acme", AppID: "${APP}"}, {Owner: "b", AppID: "12"}}}
	if got := chuckAppID(c, "acme", env(map[string]string{"APP": "7"})); got != 7 {
		t.Errorf("resolved: %d", got)
	}
	if got := chuckAppID(c, "acme", env(nil)); got != 0 {
		t.Errorf("unset: %d", got)
	}
	if got := chuckAppID(c, "b", env(nil)); got != 12 {
		t.Errorf("literal: %d", got)
	}
}
