package setupapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fake is github.com and api.github.com in one server.
type fake struct {
	mu sync.Mutex
	// polls is what each device flow poll answers, in turn.
	polls        []string
	revoked      []string
	calls        []string
	revokeStatus int
	// userID is who GET /user names.
	userID int64
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	switch r.Method + " " + r.URL.Path {
	case "POST /login/device/code":
		_, _ = io.WriteString(w, `{"device_code":"dev","user_code":"AB12-CD34","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`)
	case "POST /login/oauth/access_token":
		if len(f.polls) == 0 {
			_, _ = io.WriteString(w, `{"error":"authorization_pending"}`)
			return
		}
		_, _ = io.WriteString(w, f.polls[0])
		f.polls = f.polls[1:]
	case "DELETE /applications/Iv1.id/token":
		id, secret, _ := r.BasicAuth()
		var in struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.Unmarshal(body, &in)
		if id != "Iv1.id" || secret != "shh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.revokeStatus != 0 {
			w.WriteHeader(f.revokeStatus)
			return
		}
		f.revoked = append(f.revoked, in.AccessToken)
		w.WriteHeader(http.StatusNoContent)
	case "GET /user":
		if r.Header.Get("Authorization") != "Bearer ghu_t" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprintf(w, `{"login":"someone","id":%d}`, f.userID)
	case "POST /moved":
		http.Redirect(w, r, "/user", http.StatusMovedPermanently)
	default:
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"Resource not accessible"}`)
	}
}

func newApp(t *testing.T, f *fake) (*App, *[]time.Duration) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	slept := &[]time.Duration{}
	return &App{
		ClientID: "Iv1.id", ClientSecret: "shh", GitHubURL: srv.URL, APIURL: srv.URL,
		Sleep: func(ctx context.Context, d time.Duration) error {
			*slept = append(*slept, d)
			return ctx.Err()
		},
	}, slept
}

func wantRevoked(t *testing.T, f *fake) {
	t.Helper()
	if !slices.Equal(f.revoked, []string{"ghu_t"}) {
		t.Fatalf("revoked %q, want the one token once", f.revoked)
	}
}

func TestApplyRevokesAfterSuccess(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	var kept *Client
	err := a.Apply(context.Background(), "ghu_t", func(ctx context.Context, c *Client) error {
		kept = c
		var u struct{ Login string }
		if err := c.Do(ctx, http.MethodGet, "/user", nil, &u); err != nil {
			return err
		}
		if u.Login != "someone" {
			t.Errorf("login %q", u.Login)
		}
		if len(f.revoked) != 0 {
			t.Error("revoked before the apply ended")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantRevoked(t, f)
	if err := kept.Do(context.Background(), http.MethodGet, "/user", nil, nil); err == nil {
		t.Error("a client kept past its apply still works")
	}
}

func TestApplyRevokesAfterFailure(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	err := a.Apply(context.Background(), "ghu_t", func(ctx context.Context, c *Client) error {
		return c.Do(ctx, http.MethodPost, "/orgs/o/rulesets", map[string]string{"name": "n"}, nil)
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || apiErr.Message != "Resource not accessible" {
		t.Fatalf("got %v", err)
	}
	if errors.Is(err, ErrNotRevoked) {
		t.Error("says not revoked")
	}
	wantRevoked(t, f)
}

func TestApplyRevokesAfterPanic(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic swallowed")
			}
		}()
		_ = a.Apply(context.Background(), "ghu_t", func(context.Context, *Client) error { panic("boom") })
	}()
	wantRevoked(t, f)
}

func TestApplyRevokesAfterCancel(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	err := a.Apply(ctx, "ghu_t", func(ctx context.Context, _ *Client) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrNotRevoked) {
		t.Fatalf("got %v", err)
	}
	wantRevoked(t, f)
}

func TestApplyReportsFailedRevoke(t *testing.T) {
	f := &fake{revokeStatus: http.StatusInternalServerError}
	a, _ := newApp(t, f)
	fnErr := errors.New("apply failed")
	for _, want := range []error{nil, fnErr} {
		err := a.Apply(context.Background(), "ghu_t", func(context.Context, *Client) error { return want })
		if !errors.Is(err, ErrNotRevoked) || (want != nil && !errors.Is(err, want)) {
			t.Errorf("fn error %v: got %v", want, err)
		}
		if strings.Contains(err.Error(), "ghu_t") || strings.Contains(err.Error(), "shh") {
			t.Errorf("error quotes a credential: %v", err)
		}
	}
}

func TestDoRefusesRedirectsAndBadPaths(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	err := a.Apply(context.Background(), "ghu_t", func(ctx context.Context, c *Client) error {
		var apiErr *APIError
		if err := c.Do(ctx, http.MethodPost, "/moved", nil, nil); !errors.As(err, &apiErr) || apiErr.Status != 301 {
			t.Errorf("redirected write: got %v", err)
		}
		if err := c.Do(ctx, http.MethodGet, "@evil.example/x", nil, nil); err == nil {
			t.Error("a path that changes the host was sent")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.calls, "GET /user") {
		t.Errorf("followed the redirect: %q", f.calls)
	}
}

func TestApplyDevice(t *testing.T) {
	f := &fake{polls: []string{
		`{"error":"authorization_pending"}`,
		`{"error":"slow_down","interval":10}`,
		`{"access_token":"ghu_t","refresh_token":"ghr_r","expires_in":28800}`,
	}}
	a, slept := newApp(t, f)
	var shown DeviceCode
	ran := false
	err := a.ApplyDevice(context.Background(), func(d DeviceCode) { shown = d }, func(ctx context.Context, c *Client) error {
		ran = true
		return c.Do(ctx, http.MethodGet, "/user", nil, nil)
	})
	if err != nil || !ran {
		t.Fatal(ran, err)
	}
	if shown.UserCode != "AB12-CD34" || shown.VerificationURI != "https://github.com/login/device" {
		t.Errorf("shown %+v", shown)
	}
	if want := []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second}; !slices.Equal(*slept, want) {
		t.Errorf("waited %v, want %v", *slept, want)
	}
	wantRevoked(t, f)
}

func TestApplyDeviceSignInFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		polls []string
		want  string
	}{
		{"denied", []string{`{"error":"access_denied"}`}, "access_denied"},
		{"expired", []string{`{"error":"expired_token"}`}, "expired_token"},
		{"never entered", nil, "expired before it was entered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{polls: tc.polls}
			a, _ := newApp(t, f)
			err := a.ApplyDevice(context.Background(), func(DeviceCode) {}, func(context.Context, *Client) error {
				t.Error("ran without a sign-in")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v", err)
			}
			if len(f.calls) > 200 {
				t.Errorf("polled %d times", len(f.calls))
			}
		})
	}
}

func TestNoSignInWithoutTheSecret(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	a.ClientSecret = ""
	err := a.ApplyDevice(context.Background(), func(DeviceCode) { t.Error("asked for a sign-in") },
		func(context.Context, *Client) error { return nil })
	if err == nil || len(f.calls) != 0 {
		t.Fatalf("err %v, calls %q", err, f.calls)
	}
}

// Minting an installation token takes a JWT signed with the App's key. This
// package gets neither: it may not import anything that signs or reads a
// key, nor the client chuck's worker App mints with.
func TestCannotMintInstallationTokens(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for _, im := range parsed.Imports {
			path := strings.Trim(im.Path.Value, `"`)
			if strings.Contains(path, ".") || strings.HasPrefix(path, "crypto") || strings.HasSuffix(path, "/pem") ||
				strings.HasPrefix(path, "os/exec") {
				t.Errorf("%s imports %s", name, path)
			}
		}
		if strings.Contains(string(src), "access_tokens") || strings.Contains(string(src), "/installations") {
			t.Errorf("%s names an installation token endpoint", name)
		}
	}
	if checked == 0 {
		t.Fatal("checked no files")
	}
}

func TestApplyPanicReportsFailedRevoke(t *testing.T) {
	f := &fake{revokeStatus: http.StatusInternalServerError}
	a, _ := newApp(t, f)
	defer func() {
		err, ok := recover().(error)
		if !ok || !errors.Is(err, ErrNotRevoked) || !strings.Contains(err.Error(), "boom") {
			t.Errorf("panic value %v", err)
		}
	}()
	_ = a.Apply(context.Background(), "ghu_t", func(context.Context, *Client) error { panic("boom") })
}

func TestApplyWeb(t *testing.T) {
	cases := []struct {
		name    string
		token   string
		userID  int64
		ran     bool
		want    string
		revoked bool
	}{
		{name: "the person who pressed", token: `{"access_token":"ghu_t","refresh_token":"ghr_x"}`, userID: 7, ran: true, revoked: true},
		{name: "someone else", token: `{"access_token":"ghu_t"}`, userID: 8, want: "different person", revoked: true},
		{name: "no person named", token: `{"access_token":"ghu_t"}`, userID: 0, want: "different person", revoked: true},
		{name: "code refused", token: `{"error":"bad_verification_code"}`, userID: 7, want: "bad_verification_code"},
		{name: "no token", token: `{}`, userID: 7, want: "no token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{polls: []string{tc.token}, userID: 7}
			a, _ := newApp(t, f)
			ran := false
			err := a.ApplyWeb(context.Background(), "code", "verifier", tc.userID, func(context.Context, *Client) error {
				ran = true
				return nil
			})
			if ran != tc.ran {
				t.Errorf("ran %v", ran)
			}
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			if tc.revoked {
				wantRevoked(t, f)
			} else if len(f.revoked) != 0 {
				t.Errorf("revoked %q", f.revoked)
			}
		})
	}
}

// No sign-in starts, and no code is traded, for a token that could not be
// revoked.
func TestWebSignInNeedsTheSecret(t *testing.T) {
	f := &fake{}
	a, _ := newApp(t, f)
	a.ClientSecret = ""
	if _, err := a.AuthorizeURL("s", "c", "someone"); err == nil {
		t.Error("AuthorizeURL without a secret")
	}
	err := a.ApplyWeb(context.Background(), "code", "verifier", 7, func(context.Context, *Client) error { return nil })
	if err == nil || len(f.calls) != 0 {
		t.Errorf("error %v, calls %q", err, f.calls)
	}
}
