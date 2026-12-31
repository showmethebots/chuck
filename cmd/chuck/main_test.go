package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/web"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestValidateShippedConfig(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"validate"},
		env(map[string]string{"CHUCK_CONFIG_DIR": "../../config"}), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, errOut.String())
	}
}

// A config directory left over from the project-manager framing must not
// pass: its rules no longer hold, and someone may still expect them to.
func TestValidateRejectsRetiredConfig(t *testing.T) {
	dir := copyShippedConfig(t)
	for _, name := range retiredConfig {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"validate"},
		env(map[string]string{"CHUCK_CONFIG_DIR": dir}), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, name := range retiredConfig {
		if !strings.Contains(errOut.String(), name) {
			t.Errorf("stderr does not name %s: %s", name, errOut.String())
		}
	}
}

func TestValidateMissingDir(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"validate"},
		env(map[string]string{"CHUCK_CONFIG_DIR": filepath.Join(t.TempDir(), "nope")}), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
}

// copyShippedConfig returns a temp directory holding the shipped
// chuck.yaml.
func copyShippedConfig(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../config/chuck.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "chuck.yaml"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidateReportsBadChuckConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "chuck.yaml"), []byte("humans: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"validate"},
		env(map[string]string{"CHUCK_CONFIG_DIR": dir}), &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "humans: at least one") {
		t.Fatalf("exit %d, stderr: %s", code, errOut.String())
	}
}

// A missing or impossible code_owner stops chuck validate, beside whatever
// else is wrong (#167).
func TestValidateCodeOwner(t *testing.T) {
	for _, tc := range []struct{ name, line string }{
		{"missing", ""},
		{"empty", `code_owner: ""`},
		{"at sign", `code_owner: "@cwinters8"`},
		{"spaces", "code_owner: not a login"},
	} {
		dir := copyShippedConfig(t)
		p := filepath.Join(dir, "chuck.yaml")
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		s := strings.Replace(string(b), "code_owner: cwinters8", tc.line, 1)
		s = strings.Replace(s, "\ntick: 30m", "\ntick: 1s", 1)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		code := run(context.Background(), []string{"validate"}, env(map[string]string{"CHUCK_CONFIG_DIR": dir}), &out, &errOut)
		if got := errOut.String(); code == 0 || !strings.Contains(got, "code_owner: ") || !strings.Contains(got, "tick: ") {
			t.Errorf("%s: exit %d, stderr: %s", tc.name, code, got)
		}
	}
}

func TestValidateLoopFiles(t *testing.T) {
	good := "../../internal/config/testdata/loop/valid/spec-example.json"
	bad := "../../internal/config/testdata/loop/invalid/wip-zero.json"
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"validate", good, bad},
		env(map[string]string{"CHUCK_CONFIG_DIR": "../../config"}), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), "spec-example.json is valid") || !strings.Contains(errOut.String(), "wip_limit") {
		t.Fatalf("stdout: %s\nstderr: %s", out.String(), errOut.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"replay"}, env(nil), &out, &errOut); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}

// run refuses to start on invalid config, before touching the DB.
func TestRunFailsFastOnBadConfig(t *testing.T) {
	cfgDir := copyShippedConfig(t)
	if err := os.WriteFile(filepath.Join(cfgDir, "slack.yaml"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "state.db")
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"run"}, env(map[string]string{
		"CHUCK_CONFIG_DIR": cfgDir,
		"CHUCK_DB_PATH":    dbPath,
	}), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("database was created despite invalid config")
	}
}

func TestIntegrations(t *testing.T) {
	if got := integrations(""); len(got) != 0 {
		t.Fatalf("no secret: %v, want none", got)
	}
	if got := strings.Join(integrations("s"), ","); got != "github_webhook" {
		t.Fatalf("with secret: %s", got)
	}
}

func TestLoopTurnsOnOnlyWhenEveryReferenceResolves(t *testing.T) {
	c, err := checkConfigDir("../../config")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	full := map[string]string{
		"GITHUB_APP_ID": "123", "GITHUB_APP_PRIVATE_KEY": pemKey,
		"GITHUB_OAUTH_CLIENT_ID": "Iv1.x", "GITHUB_OAUTH_CLIENT_SECRET": "secret-value",
		"CHUCK_WORKER_IMAGE": "registry.fly.io/chuck-workers:abc",
	}
	for missing := range full {
		partial := map[string]string{}
		for k, v := range full {
			if k != missing {
				partial[k] = v
			}
		}
		eng, _, err := newEngine(c, env(partial), nil, log)
		if err != nil || eng != nil {
			t.Errorf("without %s: engine %v, err %v; want the loop off", missing, eng != nil, err)
		}
	}
	if strings.Contains(logs.String(), "secret-value") || strings.Contains(logs.String(), "PRIVATE KEY") {
		t.Errorf("a secret reached the log: %s", logs.String())
	}
	eng, workers, err := newEngine(c, env(full), nil, log)
	if err != nil || eng == nil {
		t.Fatalf("with everything set: %v, %v", eng, err)
	}
	if eng.Tick != 30*time.Minute || len(eng.Humans) != 1 || len(eng.GitHub.Apps()) != 1 {
		t.Errorf("engine %+v", eng)
	}
	if workers != nil || eng.Launcher != nil {
		t.Errorf("workers on with no launcher configured")
	}
}

func TestWorkersNeedOneLauncherAndASafeURL(t *testing.T) {
	c, err := checkConfigDir("../../config")
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	base := func() map[string]string {
		return map[string]string{
			"GITHUB_APP_ID": "123", "GITHUB_APP_PRIVATE_KEY": pemKey,
			"GITHUB_OAUTH_CLIENT_ID": "Iv1.x", "GITHUB_OAUTH_CLIENT_SECRET": "s",
			"CHUCK_WORKER_IMAGE": "registry.fly.io/chuck-workers:abc",
		}
	}
	log := slog.New(slog.DiscardHandler)
	for _, tc := range []struct {
		name string
		set  map[string]string
		ok   bool
	}{
		{"fly", map[string]string{"FLY_WORKERS_API_TOKEN": "t", "CHUCK_PUBLIC_URL": "https://chuck.example.com/"}, true},
		{"local", map[string]string{"CHUCK_WORKER_LOCAL_BIN": "/bin/true", "CHUCK_PUBLIC_URL": "http://localhost:8080"}, true},
		{"both", map[string]string{"FLY_WORKERS_API_TOKEN": "t", "CHUCK_WORKER_LOCAL_BIN": "/bin/true", "CHUCK_PUBLIC_URL": "https://c.example.com"}, false},
		{"no url", map[string]string{"FLY_WORKERS_API_TOKEN": "t"}, false},
		{"plain http off localhost", map[string]string{"FLY_WORKERS_API_TOKEN": "t", "CHUCK_PUBLIC_URL": "http://chuck.example.com"}, false},
		{"userinfo", map[string]string{"FLY_WORKERS_API_TOKEN": "t", "CHUCK_PUBLIC_URL": "https://u:p@chuck.example.com"}, false},
	} {
		e := base()
		for k, v := range tc.set {
			e[k] = v
		}
		eng, workers, err := newEngine(c, env(e), nil, log)
		if tc.ok {
			if err != nil || workers == nil || eng.Launcher == nil {
				t.Errorf("%s: workers %v, err %v", tc.name, workers != nil, err)
			} else if strings.HasSuffix(workers.URL, "/") {
				t.Errorf("%s: URL %q keeps its trailing slash", tc.name, workers.URL)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// The dashboard comes on with the loop and only with it, logs in through
// the first app's OAuth client, admits only config/chuck.yaml's humans,
// and sends presses to the engine.
func TestDashboardComesOnWithTheLoop(t *testing.T) {
	c, err := checkConfigDir("../../config")
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	full := map[string]string{
		"GITHUB_APP_ID": "123", "GITHUB_APP_PRIVATE_KEY": pemKey,
		"GITHUB_OAUTH_CLIENT_ID": "Iv1.x", "GITHUB_OAUTH_CLIENT_SECRET": "secret-value",
		"CHUCK_WORKER_IMAGE": "registry.fly.io/chuck-workers:abc",
	}
	ctx := context.Background()
	store, err := memory.Open(ctx, filepath.Join(t.TempDir(), "chuck.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	log := slog.New(slog.DiscardHandler)

	partial := map[string]string{}
	for k, v := range full {
		if k != "GITHUB_OAUTH_CLIENT_SECRET" {
			partial[k] = v
		}
	}
	eng, _, err := newEngine(c, env(partial), store, log)
	if err != nil {
		t.Fatal(err)
	}
	if a, p := newDashboard(c, env(partial), store, eng, log); a != nil || p != nil {
		t.Fatal("dashboard on with the loop off")
	}
	srv := &web.Server{Log: log, Interval: time.Hour}
	srv.Auth, srv.Pages = newDashboard(c, env(partial), store, eng, log)
	for _, path := range []string{"/", "/signin", "/login", "/spend", "/favicon.ico"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("loop off: GET %s = %d, want 404", path, rec.Code)
		}
	}

	eng, _, err = newEngine(c, env(full), store, log)
	if err != nil || eng == nil {
		t.Fatalf("loop on: %v, %v", eng, err)
	}
	srv.Auth, srv.Pages = newDashboard(c, env(full), store, eng, log)
	if srv.Auth == nil || srv.Pages == nil {
		t.Fatal("dashboard off with the loop on")
	}
	if srv.Auth.ClientID != "Iv1.x" || srv.Auth.ClientSecret != "secret-value" {
		t.Errorf("OAuth client %q", srv.Auth.ClientID)
	}
	// The setup App is apart: without its variables the dashboard is still on.
	if srv.Auth.Setup != nil {
		t.Error("setup App configured without its variables")
	}
	withSetup := maps.Clone(full)
	withSetup["CHUCK_SETUP_CLIENT_ID"], withSetup["CHUCK_SETUP_CLIENT_SECRET"] = "Iv1.setup", "setup-secret"
	if a, _ := newDashboard(c, env(withSetup), store, eng, log); a == nil || a.Setup == nil ||
		a.Setup.ClientID != "Iv1.setup" || a.Setup.ClientSecret != "setup-secret" {
		t.Error("setup App not configured from its variables")
	}
	if srv.Pages.Actions != eng {
		t.Error("presses do not go to the engine")
	}
	if srv.Pages.Issues != eng {
		t.Error("the repo page does not read open issues through the engine")
	}
	if srv.Pages.MonthlyCapUSD != 100 || srv.Pages.PerRepoCapUSD != 60 {
		t.Errorf("caps %v, %v", srv.Pages.MonthlyCapUSD, srv.Pages.PerRepoCapUSD)
	}
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || !strings.Contains(loc, "client_id=Iv1.x") {
		t.Errorf("GET /login = %d to %q", rec.Code, loc)
	}

	now := time.Now()
	for _, tc := range []struct {
		id   int64
		want int
	}{{40615752, http.StatusOK}, {1, http.StatusFound}} {
		tok := fmt.Sprintf("token-%d", tc.id)
		if _, err := store.CreateSession(ctx, tok, memory.Session{UserID: tc.id, Login: "u", CSRF: "c"}, now, time.Hour); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/", "/spend", "/webhooks"} {
			req := httptest.NewRequest("GET", path, nil)
			req.AddCookie(&http.Cookie{Name: "__Host-chuck_session", Value: tok})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("user %d: GET %s = %d, want %d", tc.id, path, rec.Code, tc.want)
			}
			if tc.want == http.StatusOK && rec.Header().Get("Content-Security-Policy") == "" {
				t.Errorf("GET %s has no CSP", path)
			}
		}
	}
}

// Issue #73: validate checks the builders a loop.json names against
// chuck.yaml's, so a consumer's CI catches a typo before chuck turns the
// repo off for it.
func TestValidateChecksLoopBuildersAgainstChuckYAML(t *testing.T) {
	dir := copyShippedConfig(t)
	cy := filepath.Join(dir, "chuck.yaml")
	shipped, err := os.ReadFile(cy)
	if err != nil {
		t.Fatal(err)
	}
	// Swap the shipped builders for one named tinker.
	withTinker := regexp.MustCompile(`(?m)^builders:\n(?:[ \t]+.*\n)+`).ReplaceAllLiteralString(string(shipped),
		"builders:\n  - {name: tinker, app_id: 11, bot_id: 22, branch_prefix: tinker/}\n")
	if withTinker == string(shipped) {
		t.Fatal("the shipped chuck.yaml has no builders block to replace")
	}
	if err := os.WriteFile(cy, []byte(withTinker), 0o644); err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile("../../internal/config/testdata/loop/valid/minimal.json")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, builders string) string {
		p := filepath.Join(t.TempDir(), name)
		b := strings.Replace(string(base), `"default_branch"`, `"builders": `+builders+`, "default_branch"`, 1)
		if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good, bad := write("good.json", `["tinker"]`), write("bad.json", `["ghost"]`)
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"validate", good, bad},
		env(map[string]string{"CHUCK_CONFIG_DIR": dir}), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1; stderr: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), good+" is valid") {
		t.Errorf("stdout: %s", out.String())
	}
	if !strings.Contains(errOut.String(), `"ghost" is not a builder in config/chuck.yaml`) {
		t.Errorf("stderr: %s", errOut.String())
	}
}
