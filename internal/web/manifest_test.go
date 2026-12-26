package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A home screen install (#173) fetches the manifest and its icons without
// the session cookie, so each must be served to a request that has none,
// with the page headers, as the type a browser will take.
func TestHomeScreenManifestAndIcons(t *testing.T) {
	f := newPagesFixture(t)
	body := f.get("/").Body.String()
	for _, want := range []string{
		`<link rel="manifest" href="/static/manifest.json">`,
		`<link rel="icon" type="image/png" href="/static/favicon.png">`,
		`<link rel="apple-touch-icon" href="/static/apple-touch-icon.png">`,
		`<meta name="apple-mobile-web-app-title" content="chuck">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("home page lacks %s", want)
		}
	}

	rec := f.do(httptest.NewRequest(http.MethodGet, "/static/manifest.json", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("manifest: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	checkPageHeaders(t, "/static/manifest.json", rec)
	var m struct {
		Name, Scope, Display string
		StartURL             string `json:"start_url"`
		Icons                []struct{ Src, Sizes, Type, Purpose string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.Name != "chuck" || m.StartURL != "/" || m.Scope != "/" || m.Display != "standalone" {
		t.Errorf("manifest = %+v", m)
	}
	maskable := false
	type icon struct{ src, sizes string }
	icons := []icon{{"/static/apple-touch-icon.png", "180x180"}, {"/static/favicon.png", "64x64"}}
	for _, i := range m.Icons {
		if i.Type != "image/png" {
			t.Errorf("%s: type %q", i.Src, i.Type)
		}
		maskable = maskable || i.Purpose == "maskable"
		icons = append(icons, icon{i.Src, i.Sizes})
	}
	if len(m.Icons) == 0 || !maskable {
		t.Errorf("manifest icons = %+v, want some and one maskable", m.Icons)
	}
	for _, i := range icons {
		rec := f.do(httptest.NewRequest(http.MethodGet, i.src, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
			t.Errorf("%s: %d %q", i.src, rec.Code, rec.Header().Get("Content-Type"))
			continue
		}
		checkPageHeaders(t, i.src, rec)
		cfg, err := png.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Errorf("%s: %v", i.src, err)
			continue
		}
		if got := fmt.Sprintf("%dx%d", cfg.Width, cfg.Height); got != i.sizes {
			t.Errorf("%s is %s, want %s", i.src, got, i.sizes)
		}
	}
}

// A signed-out page request lands on chuck's own sign-in page (#177), not
// straight on GitHub: iOS reads the title and icon without the session
// cookie, and on GitHub's page it took GitHub's icon. The page carries
// the same icon tags as the dashboard, shows nothing from the store, and
// links to /login, which still starts the flow.
func TestSignedOutLandsOnChucksSignInPage(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	rec := f.do(httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/signin" {
		t.Fatalf("GET / signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = f.do(httptest.NewRequest(http.MethodGet, "/signin", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("/signin: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	checkPageHeaders(t, "/signin", rec)
	body := rec.Body.String()
	for _, want := range []string{
		`<link rel="manifest" href="/static/manifest.json">`,
		`<link rel="icon" type="image/png" href="/static/favicon.png">`,
		`<link rel="apple-touch-icon" href="/static/apple-touch-icon.png">`,
		`<meta name="apple-mobile-web-app-title" content="chuck">`,
		`<title>chuck</title>`,
		`href="/login"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/signin lacks %s", want)
		}
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "<form") || strings.Contains(body, "showmethebots") {
		t.Error("/signin has a script, a form or store content")
	}
	// Its head tags are the dashboard's own, so the two cannot drift apart.
	home := f.get("/").Body.String()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "<link ") || strings.HasPrefix(line, "<meta name=\"apple") || strings.HasPrefix(line, "<meta name=\"theme") {
			if !strings.Contains(home, line) {
				t.Errorf("/signin head line not on the dashboard: %s", line)
			}
		}
	}
	// /login still starts GitHub's flow, unchanged.
	rec = f.do(httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "/login/oauth/authorize?") {
		t.Errorf("/login: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// The root icon paths answer with the mascot without a session (#177),
// byte for byte the file under /static/.
func TestRootIconsAnswerWithoutASession(t *testing.T) {
	f := newPagesFixture(t)
	for path, name := range rootIcons {
		rec := f.do(httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Header().Get("Content-Type"))
			continue
		}
		checkPageHeaders(t, path, rec)
		want := f.do(httptest.NewRequest(http.MethodGet, "/static/"+name, nil)).Body.Bytes()
		if len(want) == 0 || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Errorf("%s is not /static/%s", path, name)
		}
	}
	if len(rootIcons) != 3 {
		t.Errorf("rootIcons = %v", rootIcons)
	}
}
