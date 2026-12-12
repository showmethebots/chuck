package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/showmethebots/chuck/internal/egress"
	"github.com/showmethebots/chuck/internal/worker"
)

// TestConfinedRunStartsEveryCommandThroughStart checks that, once
// confined, git, setup and claude all start through the confinement's
// start (the egress namespace) with the proxy in their environment, and
// that refusals reach the log tail and evidence/egress.log.
func TestConfinedRunStartsEveryCommandThroughStart(t *testing.T) {
	f := newFakeChuck(t, baseSpec("validate"))
	base := origin(t)
	f.spec.Ref = gitT(t, filepath.Join(base, "acme", "shop.git"), "rev-parse", "main")
	f.spec.Setup = "true"
	f.spec.Egress = []string{"github.com"}
	w, home := newTestRunner(t, f, base, fakeClaude(t, "echo '"+okResult+"'"))
	var started atomic.Int32
	var names []string
	var stopped atomic.Bool
	w.confine = func(spec worker.Spec) (func(), error) {
		if strings.Join(spec.Egress, ",") != "github.com" {
			t.Errorf("confine got egress %v", spec.Egress)
		}
		w.start = func(cmd *exec.Cmd) error {
			started.Add(1)
			names = append(names, filepath.Base(cmd.Path))
			return cmd.Start()
		}
		w.proxyEnv = proxyEnv("http://127.0.0.1:1")
		w.egressEvent(egress.Event{Method: "CONNECT", Host: "cdn.example.net", Port: 443, Allowed: true, Reason: "not on the allowlist"})
		w.egressEvent(egress.Event{Method: "CONNECT", Host: "github.com", Port: 443, Allowed: true})
		return func() { stopped.Store(true) }, nil
	}
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !stopped.Load() {
		t.Error("the confinement was not undone")
	}
	got := strings.Join(names, ",")
	if !strings.Contains(got, "git") || !strings.Contains(got, "bash") || !strings.HasSuffix(got, "claude") {
		t.Errorf("commands started through start: %s", got)
	}
	env := readFile(t, filepath.Join(home, "claude.env"))
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:1\n", "https_proxy=http://127.0.0.1:1\n", "NODE_USE_ENV_PROXY=1\n",
		"NO_PROXY=localhost,127.0.0.1,::1\n", "no_proxy=localhost,127.0.0.1,::1\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("claude env lacks %q", want)
		}
	}
	v, ev, _ := f.posted()
	if v == nil || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	if !strings.Contains(v.LogTail, "egress: would refuse (report-only, let through) CONNECT cdn.example.net:443") ||
		strings.Contains(v.LogTail, "github.com:443") {
		t.Errorf("log tail:\n%s", v.LogTail)
	}
	files := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(ev))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
	}
	if log := files["egress.log"]; !strings.Contains(log, `"host":"cdn.example.net"`) || strings.Count(log, "\n") != 1 {
		t.Errorf("evidence egress.log = %q", log)
	}
}

// TestConfineFailurePostsErrorWithoutRunning checks that a run whose
// egress cannot be confined starts nothing and says why.
func TestConfineFailurePostsErrorWithoutRunning(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	w, home := newTestRunner(t, f, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	w.confine = func(worker.Spec) (func(), error) { return nil, errors.New("no namespace") }
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := f.posted()
	if v == nil || v.Error != "egress: no namespace" {
		t.Fatalf("verdict %+v", v)
	}
	if f.tokens.Load() != 0 {
		t.Error("fetched a GitHub token for an unconfined run")
	}
	if _, err := exec.Command("test", "-e", filepath.Join(home, "work")).CombinedOutput(); err == nil {
		t.Error("checked out the repo")
	}
}

func TestUnconfinedRunSaysSo(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	w, _ := newTestRunner(t, f, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := f.posted()
	if v == nil || !strings.Contains(v.LogTail, "egress is not confined") {
		t.Fatalf("verdict %+v", v)
	}
}

// TestPlantedEgressLogIsReplaced checks that an evidence/egress.log the
// repo or claude wrote never reaches chuck: chuck-worker's own record
// takes its place, and with no refusals there is no egress.log at all.
func TestPlantedEgressLogIsReplaced(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "egress.log"), []byte(`{"host":"planted.example"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, own := range [][]byte{[]byte(`{"host":"real.example"}` + "\n"), nil} {
		ev, err := evidenceTar(dir, map[string][]byte{"egress.log": own})
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		tr := tar.NewReader(bytes.NewReader(ev))
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(tr)
			if _, dup := files[h.Name]; dup {
				t.Errorf("%s is in the evidence twice", h.Name)
			}
			files[h.Name] = string(b)
		}
		if files["shot.png"] != "png" {
			t.Errorf("own %q: other evidence lost: %v", own, files)
		}
		log, ok := files["egress.log"]
		if strings.Contains(log, "planted") || (own == nil && ok) || (own != nil && log != string(own)) {
			t.Errorf("own %q: egress.log = %q, present %v", own, log, ok)
		}
	}
}
