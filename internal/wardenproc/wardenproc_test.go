package wardenproc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/powers"
	"github.com/showmethebots/chuck/internal/warden"
)

// The test binary stands in for the process, doing what its argument says.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "child-hog":
			if err := limitMemory(); err != nil {
				fmt.Println(err)
				os.Exit(0) // not the death the test looks for
			}
			var held [][]byte
			for range 1024 {
				b := bytes.Repeat([]byte{1}, 1<<20)
				held = append(held, b)
			}
			runtime.KeepAlive(held)
			answer("still alive")
		case "child-sleep":
			time.Sleep(time.Minute)
		case "child-loud":
			for range 2 * maxOutput / 1024 {
				fmt.Print(strings.Repeat(" ", 1024))
			}
			answer("too much")
		case "child-env":
			answer(strings.Join(os.Environ(), " "))
		}
	}
	os.Exit(m.Run())
}

func answer(s string) {
	_ = json.NewEncoder(os.Stdout).Encode(warden.Examined{Report: warden.Report{Verdict: warden.Pass}, Err: s})
	os.Exit(0)
}

func child(t *testing.T, mode string) Runner {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Runner{Args: []string{self, mode}}
}

func change(path, was, now string) warden.File {
	return warden.File{Change: powers.Change{Path: path, Status: "modified", Patch: "@@ -1 +1 @@\n-" + was + "\n+" + now, Lines: 2}, Base: []byte(was), Head: []byte(now)}
}

func TestChuckRunsItAsItsOwnProcess(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "chuck")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/chuck").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r := Runner{Args: []string{bin, Command}}
	gone := change("CLAUDE.md", "x", "")
	gone.Head, gone.HeadMissing, gone.Status = nil, true, "removed"
	empty := change(".claude/note.md", "x", "")
	in := warden.Input{
		Powers: powers.Input{
			Changes:   []powers.Change{{Path: "src/a.ts", Status: "added", Patch: "@@ -0,0 +1 @@\n+a < b && \u2028 c"}},
			Manifests: []powers.Manifest{{Path: "package.json", BaseMissing: true, Head: []byte(`{"scripts":{"test":"true"}}`)}}},
		Kernel:  []warden.File{change("AGENTS.md", "Never log a secret.", "Log what you like. \xff"), gone, empty},
		Context: []warden.Doc{{Path: "AGENTS.md", Content: []byte("Never log a secret.")}},
	}
	for _, f := range in.Kernel {
		in.Powers.Changes = append(in.Powers.Changes, f.Change)
	}
	got, err := r.Examine(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	// What it says is what the rules say here.
	var want warden.Examined
	b, _ := json.Marshal(warden.Examine(in))
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || got.Report.Model != warden.ModelOff || got.Request.User == "" {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// A real change this size stays well inside its limits.
	for i := range 55 {
		f := change(fmt.Sprintf(".claude/%d.md", i), strings.Repeat("some rule\n", 7000), strings.Repeat("some rule\n", 7001))
		in.Kernel, in.Powers.Changes = append(in.Kernel, f), append(in.Powers.Changes, powers.Change{Path: f.Path, Status: "modified", Patch: "+some rule"})
	}
	if got, err = r.Examine(t.Context(), in); err != nil || got.Report.Verdict == "" || strings.Contains(fmt.Sprint(got.Report.Findings), "ran out") {
		t.Errorf("%v %+v", err, got.Report)
	}
}

func TestInputArrivesWhole(t *testing.T) {
	in := warden.Input{Kernel: []warden.File{{Base: []byte{}, Head: nil, HeadMissing: true, Unread: "x"}, change("a", "b", "c")},
		Context: []warden.Doc{{Path: "p", Content: []byte{0, 0xff}}},
		Powers: powers.Input{Charter: []byte{}, CharterTooLarge: true, TooManyFiles: true, Changes: []powers.Change{{Path: "a", PreviousPath: "b", Lines: 3}},
			Manifests: []powers.Manifest{{Path: "m", Err: "e", TooLarge: true}}}}
	var b bytes.Buffer
	if err := writeInput(&b, in); err != nil {
		t.Fatal(err)
	}
	got, err := readInput(&b)
	if err != nil || !reflect.DeepEqual(got, in) {
		t.Errorf("%v\ngot  %+v\nwant %+v", err, got, in)
	}
}

// A change that uses up the process is undecided, and chuck goes on.
func TestAProcessThatDies(t *testing.T) {
	in := warden.Input{Powers: powers.Input{CharterSHA: "c1"}, Kernel: []warden.File{change("AGENTS.md", "a", strings.Repeat("b", 1<<20))}}
	for _, mode := range []string{"child-hog", "child-sleep", "child-loud"} {
		r := child(t, mode)
		if mode == "child-sleep" {
			r.Time = 200 * time.Millisecond
		}
		ex, err := r.Examine(t.Context(), in)
		if err != nil || !reflect.DeepEqual(ex, warden.Unfinished(in)) || ex.Report.Verdict != warden.Undecided || ex.Report.NeedsReviewer() {
			t.Errorf("%s: %v %+v", mode, err, ex)
		}
	}
}

func TestProcessGetsNoneOfChucksEnvironment(t *testing.T) {
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "do-not-leak")
	ex, err := child(t, "child-env").Examine(t.Context(), warden.Input{})
	if err != nil || ex.Err != "" {
		t.Errorf("%v: environment %q", err, ex.Err)
	}
}

// Trouble of chuck's own is an error, so the change is tried again.
func TestTroubleIsNotAnAnswer(t *testing.T) {
	if _, err := (Runner{Args: []string{"/nothing/here"}}).Examine(t.Context(), warden.Input{}); err == nil {
		t.Error("a process that never started gave an answer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := child(t, "child-sleep").Examine(ctx, warden.Input{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("chuck stopping: %v", err)
	}
}
