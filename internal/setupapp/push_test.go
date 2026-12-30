package setupapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func offer(line string) string {
	return pkt("# service=git-receive-pack\n") + "0000" + pkt(line+"\n") + "0000"
}

const (
	noRefs = zeroID + " capabilities^{}\x00report-status side-band-64k object-format=sha1"
	commit = "1111111111111111111111111111111111111111"
)

// band wraps a report, or what git says, as one side-band line.
func band(n byte, s string) string { return pkt(string([]byte{n}) + s) }

// push runs PushFirst against a git server that offers refs and answers a
// push with answer, and returns what was posted to it.
func push(t *testing.T, refs, answer string) (posted string, err error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, _ := r.BasicAuth(); user != "x-access-token" || pass != "ghu_x" {
			t.Errorf("signed in as %q", user)
		}
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /acme/app.git/info/refs?service=git-receive-pack":
			_, _ = io.WriteString(w, refs)
		case "POST /acme/app.git/git-receive-pack":
			b, _ := io.ReadAll(r.Body)
			posted = string(b)
			_, _ = io.WriteString(w, answer)
		default:
			t.Errorf("%s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	c := &Client{app: &App{GitHubURL: srv.URL}, token: "ghu_x"}
	err = c.PushFirst(context.Background(), "acme", "app", "main", commit, []byte("PACK"))
	return posted, err
}

func TestPushFirst(t *testing.T) {
	done := band(1, pkt("unpack ok\n")+pkt("ok refs/heads/main\n")+"0000") + "0000"
	posted, err := push(t, offer(noRefs), band(2, "Resolving\n")+done)
	if err != nil {
		t.Fatal(err)
	}
	// It names the ref as new, so the server refuses if there is one by then.
	if want := pkt(zeroID+" "+commit+" refs/heads/main\x00 report-status side-band-64k agent=chuck") + "0000PACK"; posted != want {
		t.Errorf("posted %q, want %q", posted, want)
	}
}

func TestPushFirstOnlyIntoAnEmptyRepo(t *testing.T) {
	for name, refs := range map[string]string{
		"a branch":        offer(commit + " refs/heads/other\x00report-status side-band-64k"),
		"sha256":          offer(zeroID + " capabilities^{}\x00report-status side-band-64k object-format=sha256"),
		"no report":       offer(zeroID + " capabilities^{}\x00side-band-64k"),
		"a page":          "<html>",
		"nothing":         "",
		"no capabilities": offer(zeroID + " capabilities^{}"),
		"cut off":         pkt("# service=git-receive-pack\n") + "0000" + "00ff" + zeroID,
		"a bad length":    pkt("# service=git-receive-pack\n") + "0000" + "0003",
	} {
		posted, err := push(t, refs, "")
		if err == nil || posted != "" {
			t.Errorf("%s: posted %q, %v", name, posted, err)
		}
		if name == "a branch" && !errors.Is(err, ErrNotEmpty) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPushFirstRefused(t *testing.T) {
	for name, tc := range map[string]struct{ answer, want string }{
		"a rule": {
			band(2, "error: GH013: Repository rule violations found.\n\n\x1b[31m- Required status check \"ci\" is expected.\n") +
				band(1, pkt("unpack ok\n")+pkt("ng refs/heads/main push declined due to repository rule violations\n")+"0000") + "0000",
			"GitHub refused the push: push declined due to repository rule violations\nerror: GH013: Repository rule violations found.\n[31m- Required status check \"ci\" is expected.",
		},
		"another branch": {band(1, pkt("unpack ok\n")+pkt("ok refs/heads/other\n")+"0000") + "0000", "GitHub did not say the push worked"},
		"no answer":      {"", "GitHub did not say the push worked"},
		"a fatal error":  {band(3, "disk full"), "GitHub did not say the push worked\ndisk full"},
		"not unpacked":   {band(1, pkt("unpack index-pack abnormal exit\n")+pkt("ok refs/heads/main\n")) + "0000", "GitHub refused the push: unpack index-pack abnormal exit"},
	} {
		if _, err := push(t, offer(noRefs), tc.answer); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %q, want %q", name, err, tc.want)
		}
	}
}

func TestPushFirstAfterTheApply(t *testing.T) {
	c := &Client{app: &App{GitHubURL: "http://127.0.0.1:1"}}
	if err := c.PushFirst(context.Background(), "o", "r", "main", commit, nil); err == nil || !strings.Contains(err.Error(), "has ended") {
		t.Errorf("%v", err)
	}
}

func TestReasonNamesTheErrors(t *testing.T) {
	for body, want := range map[string]string{
		`{"message":"Repository creation failed.","errors":[{"message":"name already exists on this account"},{"code":"custom"}]}`: "Repository creation failed. (name already exists on this account)",
		`{"message":"Validation Failed","errors":["too long"]}`:                                                                    "Validation Failed (too long)",
		`{"message":"Not Found"}`: "Not Found",
		`<html>`:                  "",
	} {
		if got := reason(strings.NewReader(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}
