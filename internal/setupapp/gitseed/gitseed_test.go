package gitseed

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"
)

var ann = Author{Name: "ann", Email: "5+ann@users.noreply.github.com"}

// git itself takes the pack in, checks every object, and reads back the
// files.
func TestCommitIsWhatGitMakes(t *testing.T) {
	files := map[string]string{
		// "a.md" sorts before the directory "a", and "a0" after it.
		"a/b/c.txt": "deep\n", "a.md": "", "a0": "x", "a/z": "x",
		"big":       strings.Repeat("0123456789abcdef", 1<<14),
		".claude/x": "no newline at the end",
	}
	id, pack, err := Commit(files, ann, time.Unix(1767052800, 0), "Set up chuck")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	git := func(in []byte, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"--git-dir", dir}, args...)...)
		cmd.Stdin = bytes.NewReader(in)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	git(nil, "init", "-q", "--bare")
	git(pack, "index-pack", "--stdin", "--strict")
	git(nil, "update-ref", "refs/heads/main", id)
	git(nil, "fsck", "--strict", "--full")

	if got, want := git(nil, "log", "--format=%an|%ae|%cn|%at|%P|%B", "main"), "ann|5+ann@users.noreply.github.com|ann|1767052800||Set up chuck\n\n"; got != want {
		t.Errorf("log %q, want %q", got, want)
	}
	names := strings.Fields(git(nil, "ls-tree", "-r", "--name-only", "main"))
	if len(names) != len(files) {
		t.Errorf("files %q", names)
	}
	for name, want := range files {
		if got := git(nil, "show", "main:"+name); got != want {
			t.Errorf("%s holds %d bytes, want %d", name, len(got), len(want))
		}
	}
	// The mode of each: a plain file.
	if modes := git(nil, "ls-tree", "-r", "--format=%(objectmode)", "main"); strings.ReplaceAll(modes, "100644\n", "") != "" {
		t.Errorf("modes %q", modes)
	}
}

func TestCommitRefuses(t *testing.T) {
	ok := map[string]string{"a": "x"}
	for name, tc := range map[string]struct {
		files map[string]string
		by    Author
	}{
		"no file":          {nil, ann},
		"a parent":         {map[string]string{"../a": "x"}, ann},
		"an absolute path": {map[string]string{"/a": "x"}, ann},
		"git's own":        {map[string]string{"a/.GIT/config": "x"}, ann},
		"both":             {map[string]string{"a": "x", "a/b": "x"}, ann},
		"no name":          {ok, Author{Email: "a@b"}},
		"a second line":    {ok, Author{Name: "ann\ncommitter x", Email: "a@b"}},
	} {
		if _, _, err := Commit(tc.files, tc.by, time.Unix(0, 0), "m"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
