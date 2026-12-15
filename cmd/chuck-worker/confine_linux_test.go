//go:build linux

package main

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestConfineRootEndToEnd is the root-only proof that chuck-worker
// confines a run: as root it runs a whole build in a child process with
// the real confineRoot, and the fake claude checks it is not root, cannot
// dial out directly, and reaches the network only through the proxy,
// which logs an unlisted host. Run it with
// sudo go test -run TestConfineRootEndToEnd ./cmd/chuck-worker.
func TestConfineRootEndToEnd(t *testing.T) {
	if os.Getenv("CHUCK_CONFINE_CHILD") == "1" {
		confineChild(t)
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace and drop privileges")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfineRootEndToEnd$", "-test.v")
	cmd.Env = append(os.Environ(), "CHUCK_CONFINE_CHILD=1")
	out, err := cmd.CombinedOutput()
	t.Logf("child:\n%s", out)
	if err != nil {
		t.Fatalf("child: %v", err)
	}
}

func confineChild(t *testing.T) {
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody user")
	}
	workerUser = "nobody"
	uid, _ := strconv.Atoi(nobody.Uid)
	gid, _ := strconv.Atoi(nobody.Gid)

	f := newFakeChuck(t, baseSpec("review"))
	f.spec.Egress = []string{"allowed.invalid"}
	base := origin(t)
	claude := fakeClaude(t, `id -u > "$HOME/uid"
curl -sS --noproxy '*' -m 5 -o /dev/null http://1.1.1.1/ 2> "$HOME/direct.err"; echo $? > "$HOME/direct.rc"
curl -sS -m 5 -o /dev/null https://unlisted.invalid/ 2> "$HOME/proxied.err"
echo '`+okResult+`'`)
	w, home := newTestRunner(t, f, base, claude)
	// nobody must reach the origin, the fake claude and HOME, and the
	// test's cleanup runs as nobody too: hand it the test's whole temp
	// tree, which holds all three.
	tree := filepath.Dir(home)
	for _, dir := range []string{base, filepath.Dir(claude)} {
		if filepath.Dir(filepath.Clean(dir)) != tree {
			t.Fatalf("%s is not under %s", dir, tree)
		}
	}
	_ = filepath.WalkDir(tree, func(p string, _ fs.DirEntry, _ error) error {
		return os.Lchown(p, uid, gid)
	})
	for d := tree; d != os.TempDir() && d != "/"; d = filepath.Dir(d) {
		_ = os.Chmod(d, 0o755)
	}
	w.confine = w.confineRoot
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != uid {
		t.Errorf("chuck-worker still runs as uid %d", os.Geteuid())
	}
	v, _, _ := f.posted()
	if v == nil || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	t.Logf("log tail:\n%s", v.LogTail)
	if got := strings.TrimSpace(readFile(t, filepath.Join(home, "uid"))); got != nobody.Uid {
		t.Errorf("claude ran as uid %s", got)
	}
	if rc := strings.TrimSpace(readFile(t, filepath.Join(home, "direct.rc"))); rc == "0" {
		t.Error("claude dialled 1.1.1.1 directly")
	}
	t.Logf("direct dial: %s", readFile(t, filepath.Join(home, "direct.err")))
	t.Logf("proxied unlisted host: %s", readFile(t, filepath.Join(home, "proxied.err")))
	if !strings.Contains(v.LogTail, "egress confined: 1 allowlist entries, report-only") ||
		!strings.Contains(v.LogTail, "would refuse (report-only, let through) CONNECT unlisted.invalid:443") {
		t.Errorf("log tail lacks the confinement or the refusal")
	}
}
