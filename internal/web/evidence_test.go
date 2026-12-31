package web

import (
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/memory"
)

var (
	pngBytes  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00")
	jpegBytes = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")
	webpBytes = []byte("RIFF\x24\x00\x00\x00WEBPVP8 \x18\x00\x00\x00")
	gifBytes  = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	pdfBytes  = []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")
	svgBytes  = []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	bareSVG   = []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`)
	htmlBytes = []byte("<!DOCTYPE html><html><script>alert(1)</script></html>")
	scriptTag = []byte("<script>alert(1)</script>")
	binBytes  = []byte{0x00, 0x01, 0x02, 0xfe, 0xff}
	textBytes = []byte("go test ./...\nok  \tgithub.com/x/y\t0.1s\n")
)

func TestEvidenceIsServedBySniffedType(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		claimed string
		content []byte
		ct      string
		inline  bool
	}{
		{"png", "shots/home.png", "image/png", pngBytes, "image/png", true},
		{"jpeg", "a.jpg", "image/jpeg", jpegBytes, "image/jpeg", true},
		{"webp", "a.webp", "image/webp", webpBytes, "image/webp", true},
		{"text", "test.log", "text/plain", textBytes, "text/plain; charset=utf-8", true},
		{"empty", "empty.txt", "", nil, "text/plain; charset=utf-8", true},
		{"gif", "a.gif", "image/gif", gifBytes, "application/octet-stream", false},
		{"pdf", "report.pdf", "application/pdf", pdfBytes, "application/octet-stream", false},
		{"svg with xml prolog", "a.svg", "image/svg+xml", svgBytes, "application/octet-stream", false},
		{"bare svg", "b.svg", "image/svg+xml", bareSVG, "application/octet-stream", false},
		{"svg after a BOM and blanks", "c.svg", "", append([]byte("\xef\xbb\xbf \n"), bareSVG...), "application/octet-stream", false},
		{"text with markup later", "t.log", "", []byte("got <nil>, want <nil>\n"), "text/plain; charset=utf-8", true},
		{"html", "page.html", "text/html", htmlBytes, "application/octet-stream", false},
		{"script tag", "x.txt", "text/plain", scriptTag, "application/octet-stream", false},
		{"binary", "core", "", binBytes, "application/octet-stream", false},
		// The worker's claim is never consulted, in either direction.
		{"html claimed png", "x.png", "image/png", htmlBytes, "application/octet-stream", false},
		{"png claimed html", "x.html", "text/html", pngBytes, "image/png", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ServeEvidence(rec, memory.Evidence{Path: c.path, ContentType: c.claimed}, c.content)
			h := rec.Result().Header
			if got := h.Get("Content-Type"); got != c.ct {
				t.Errorf("Content-Type = %q, want %q", got, c.ct)
			}
			disp := h.Get("Content-Disposition")
			wantPrefix := "attachment"
			if c.inline {
				wantPrefix = "inline"
			}
			if !bytes.HasPrefix([]byte(disp), []byte(wantPrefix+";")) {
				t.Errorf("Content-Disposition = %q, want %s with a filename", disp, wantPrefix)
			}
			if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q", got)
			}
			if got := h.Get("Content-Security-Policy"); got != evidenceCSP {
				t.Errorf("Content-Security-Policy = %q", got)
			}
			if !bytes.Equal(rec.Body.Bytes(), c.content) {
				t.Errorf("body changed")
			}
		})
	}
}

func TestEvidenceFilenameCannotBreakTheHeader(t *testing.T) {
	cases := map[string]string{
		"shots/home.png":           "home.png",
		`dir\win.txt`:              "win.txt",
		"a\"; filename=evil.html":  "a; filename=evil.html",
		"line\r\nSet-Cookie: x=1":  "lineSet-Cookie: x=1",
		"../../etc/passwd":         "passwd",
		"..":                       "",
		"dir/":                     "dir",
		"résumé.txt":               "résumé.txt",
		"nul\x00byte.txt":          "nulbyte.txt",
		"photo\u202egnp.exe":       "photognp.exe", // right-to-left override
		"a\u200b\u2066b\ufeff.txt": "ab.txt",       // zero width space, isolate, BOM
		"c1\u0085ctl.txt":          "c1ctl.txt",    // C1 control
		"bad\xffutf8.txt":          "badutf8.txt",
	}
	for in, want := range cases {
		if got := evidenceFilename(in); got != want {
			t.Errorf("evidenceFilename(%q) = %q, want %q", in, got, want)
		}
	}
	rec := httptest.NewRecorder()
	ServeEvidence(rec, memory.Evidence{Path: "a\"; x\r\nSet-Cookie: s=1.png"}, pngBytes)
	if rec.Result().Header.Get("Set-Cookie") != "" {
		t.Fatal("a filename set a header")
	}
	disp := rec.Result().Header.Get("Content-Disposition")
	if bytes.ContainsAny([]byte(disp), "\r\n") {
		t.Fatalf("Content-Disposition = %q", disp)
	}
	rec = httptest.NewRecorder()
	ServeEvidence(rec, memory.Evidence{Path: ".."}, textBytes)
	if got := rec.Result().Header.Get("Content-Disposition"); got != "inline" {
		t.Fatalf("Content-Disposition with no filename = %q", got)
	}
}

// The policy itself, not only that pages carry it: everything loads from
// chuck alone and inline script is refused, since no script-src or other
// fetch directive loosens default-src.
func TestPageCSPAllowsOnlyChuckItself(t *testing.T) {
	got := map[string]string{}
	for _, d := range strings.Split(PageCSP, ";") {
		name, val, _ := strings.Cut(strings.TrimSpace(d), " ")
		got[name] = val
	}
	want := map[string]string{
		"default-src":     "'self'",
		"base-uri":        "'none'",
		"form-action":     "'self' " + githubOrigin,
		"frame-ancestors": "'none'",
	}
	if !maps.Equal(got, want) {
		t.Errorf("PageCSP = %q", PageCSP)
	}
}

func TestPageSetsCSPAndNosniff(t *testing.T) {
	h := Page(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/r/a/b", nil))
	if got := rec.Result().Header.Get("Content-Security-Policy"); got != PageCSP {
		t.Errorf("Content-Security-Policy = %q", got)
	}
	if got := rec.Result().Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
}
