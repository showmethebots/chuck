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
