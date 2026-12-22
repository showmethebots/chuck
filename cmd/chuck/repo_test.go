package main

import (
	"bytes"
	"context"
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
	old := doctorReader
	doctorReader = noRepo{}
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

func TestRepoDoctorUsage(t *testing.T) {
	for _, args := range [][]string{
		{"o/r"},                        // no --code-owner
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
