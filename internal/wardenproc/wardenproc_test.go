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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/powers"
	"github.com/showmethebots/chuck/internal/warden"
)

// The test binary stands in for the process, doing what its argument says.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 {
		limit := func(l limits) {
			if err := setLimits(l); err != nil {
				fmt.Println(err)
				os.Exit(0) // not the death the test looks for
			}
		}
		switch os.Args[1] {
		case "child-hog":
			limit(limitsOf[PowersCommand])
			var held [][]byte
			for range 1024 {
				b := bytes.Repeat([]byte{1}, 1<<20)
				held = append(held, b)
			}
			runtime.KeepAlive(held)
			answer("still alive")
		case "child-spin":
			l := limitsOf[PowersCommand]
			l.time = time.Second
			limit(l)
			for start := time.Now(); time.Since(start) < 20*time.Second; {
			}
			answer("still going")
		case "child-panic":
			panic("out of memory, says the change\nfatal error: out of memory")
		case "child-refuses":
			fmt.Fprintln(os.Stderr, "no")
			os.Exit(1)
		case "child-killed":
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		case "child-limits":
			limit(limitsOf[WardenCommand])
			answer(fmt.Sprintf("%v", held()))
		case "child-powers-limits":
			limit(limitsOf[PowersCommand])
			answer(fmt.Sprintf("%v", held()))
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
	var err error
	if binDir, err = os.MkdirTemp("", "wardenproc"); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(binDir)
	os.Exit(code)
}

// binDir holds the programs the tests start.
var binDir string

// built is a program built as chuck's image builds chuck, without cgo, whose
// threads (and the race detector's memory) would count against the limits.
// When the tests run as root it is one the process's own user can start.
func built(t *testing.T, name string, how ...string) string {
	t.Helper()
	bin := filepath.Join(binDir, name)
	if _, err := os.Stat(bin); err == nil {
		return bin
	}
	pkg := "."
	if name == "chuck" {
		pkg = "../../cmd/chuck"
	}
	cmd := exec.Command("go", append(how, "-o", bin, pkg)...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := errors.Join(os.Chmod(binDir, 0o755), os.Chmod(bin, 0o755)); err != nil {
		t.Fatal(err)
	}
	return bin
}

func answer(s string) {
	_ = json.NewEncoder(os.Stdout).Encode(warden.Examined{Report: warden.Report{Verdict: warden.Pass}, Err: s})
	os.Exit(0)
}

// holds is what a process says it runs under.
type holds struct {
	UID, GID, Groups int
	CPU              uint64
	Nice             []string // of each thread
}

func held() string {
	var h holds
	gs, _ := os.Getgroups()
	h.UID, h.GID, h.Groups = os.Geteuid(), os.Getegid(), len(gs)
	var l syscall.Rlimit
	_ = syscall.Getrlimit(syscall.RLIMIT_CPU, &l)
	h.CPU = l.Cur
	tasks, _ := filepath.Glob("/proc/self/task/*/stat")
	for _, p := range tasks {
		b, _ := os.ReadFile(p)
		// The name, in brackets, may hold spaces; nice is the 17th after it.
		if f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:])); len(f) > 16 {
			h.Nice = append(h.Nice, f[16])
		}
	}
	b, _ := json.Marshal(h)
	return string(b)
}

func child(t *testing.T, mode string) Runner {
	t.Helper()
	return Runner{Args: []string{built(t, "wardenproc.test", "test", "-c"), mode}}
}

func change(path, was, now string) warden.File {
	return warden.File{Change: powers.Change{Path: path, Status: "modified", Patch: "@@ -1 +1 @@\n-" + was + "\n+" + now, Lines: 2}, Base: []byte(was), Head: []byte(now)}
}

func TestChuckRunsItAsItsOwnProcess(t *testing.T) {
	r := Runner{Args: []string{built(t, "chuck", "build"), WardenCommand}}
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
	if got, err = r.Examine(t.Context(), in); err != nil || got.Report.Verdict == "" || got.Ended != "" {
		t.Errorf("%v %+v", err, got.Report)
	}
}

// The powers check runs the same way, and says what it says here.
func TestPowersCheckRunsInItsOwnProcess(t *testing.T) {
	r := Runner{Args: []string{built(t, "chuck", "build"), PowersCommand}}
	in := powers.Input{Charter: []byte("```charter\nversion: 1\nhosts: [api.good.io]\n```\n"), CharterSHA: "c1",
		Changes: []powers.Change{{Path: "src/a.ts", Patch: "@@ -0,0 +1 @@\n+fetch('https://api.good.io'); fetch('https://api.evil.io')"}}}
	same := func() powers.Report {
		t.Helper()
		got, err := r.Scan(t.Context(), in)
		var want powers.Report
		b, _ := json.Marshal(powers.Scan(in))
		if json.Unmarshal(b, &want) != nil || err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%v\ngot  %+v\nwant %+v", err, got, want)
		}
		return got
	}
	if rep := same(); rep.Verdict != powers.VerdictOutside || len(rep.Findings) != 2 {
		t.Errorf("%+v", rep)
	}
	// A very large change stays well inside its limits: GitHub shows no
	// more than 20,000 lines of one, and chuck reads 4 MB of manifests.
	mod := []byte("module m\n\nrequire (\n" + strings.Repeat("\texample.com/some/module v1.2.3\n", 30000) + ")\n")
	for i := range 4 {
		in.Manifests = append(in.Manifests, powers.Manifest{Path: fmt.Sprintf("%d/go.mod", i), Base: []byte("module m\n"), Head: mod})
	}
	for i := range 300 {
		in.Changes = append(in.Changes, powers.Change{Path: fmt.Sprintf("src/%d.ts", i), Patch: "@@ -0,0 +1,67 @@\n" + strings.Repeat("+const a = 'some line of code';\n", 67)})
	}
	if rep, err := r.Scan(t.Context(), in); err != nil || rep.Ended != "" || len(rep.Findings) != 3 {
		t.Errorf("%v %+v", err, rep)
	}
}

func TestInputArrivesWhole(t *testing.T) {
	in := warden.Input{Kernel: []warden.File{{Base: []byte{}, Head: nil, HeadMissing: true, Unread: "x"}, change("a", "b", "c")},
		Context: []warden.Doc{{Path: "p", Content: []byte{0, 0xff}}},
		Powers: powers.Input{Charter: []byte{}, CharterUnread: "x", TooManyFiles: true, Changes: []powers.Change{{Path: "a", PreviousPath: "b", Lines: 3}},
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
	for mode, want := range map[string]struct{ why, log string }{
		"child-hog":     {ranOutOfMemory, "out of memory"},
		"child-spin":    {ranOutOfTime, "SIGXCPU"},
		"child-sleep":   {ranOutOfTime, "killed"},
		"child-loud":    {noAnswer, "over the limit: true"},
		"child-panic":   {crashed, "goroutine 1"}, // whatever the panic says
		"child-refuses": {didNotStart, "exit status 1: no"},
		"child-killed":  {wasKilled, "killed"},
	} {
		r := child(t, mode)
		if mode == "child-sleep" {
			r.Time = 200 * time.Millisecond
		}
		ex, err := r.Examine(t.Context(), in)
		if err != nil || !reflect.DeepEqual(ex, warden.Unfinished(in, want.why, ex.Ended)) || ex.Report.Verdict != warden.Undecided || ex.Report.NeedsReviewer() {
			t.Errorf("%s: %v %+v", mode, err, ex)
		}
		if !strings.Contains(ex.Ended, want.log) || len(ex.Ended) > 3*maxSaid {
			t.Errorf("%s: the log would say %q", mode, ex.Ended)
		}
		rep, err := r.Scan(t.Context(), in.Powers)
		if err != nil || !reflect.DeepEqual(rep, powers.Unfinished(in.Powers, want.why, rep.Ended)) || rep.Ended == "" {
			t.Errorf("%s: %v %+v", mode, err, rep)
		}
	}
}

// The process has a user of its own when chuck is root and an end the kernel
// keeps. The warden's has the lowest priority in every thread; the powers
// check, which the engine waits for, keeps chuck's.
func TestProcessHoldsLittle(t *testing.T) {
	raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	mine := strconv.Itoa(20 - raw) // Linux's call answers 20 less nice
	for mode, want := range map[string]struct {
		cpu  uint64
		nice string
	}{"child-limits": {120, "19"}, "child-powers-limits": {20, mine}} {
		ex, err := child(t, mode).Examine(t.Context(), warden.Input{})
		if err != nil {
			t.Fatal(err)
		}
		var h holds
		if err := json.Unmarshal([]byte(ex.Err), &h); err != nil {
			t.Fatalf("%s: %v: %+v", mode, err, ex)
		}
		if h.CPU != want.cpu {
			t.Errorf("%s: CPU limit %d", mode, h.CPU)
		}
		if runtime.GOOS == "linux" && (len(h.Nice) < 2 || slices.ContainsFunc(h.Nice, func(n string) bool { return n != want.nice })) {
			t.Errorf("%s: priorities %v, want %s", mode, h.Nice, want.nice)
		}
		if os.Geteuid() == 0 && (h.UID != ownID || h.GID != ownID || h.Groups != 0) {
			t.Errorf("%s: runs as %+v", mode, h)
		}
	}
}

func TestEnds(t *testing.T) {
	var e ends
	for range 3 {
		_, _ = e.Write([]byte("start"))
		_, _ = e.Write(bytes.Repeat([]byte("x"), 5000))
		_, _ = e.Write([]byte("end"))
	}
	if s := e.String(); !strings.HasPrefix(s, "startxx") || !strings.HasSuffix(s, "xxend") || !strings.Contains(s, "[...]") || len(s) > 2*maxSaid+10 {
		t.Errorf("%d bytes: %.20s", len(s), s)
	}
	e = ends{}
	_, _ = e.Write([]byte("short"))
	if e.String() != "short" {
		t.Error(e.String())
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
