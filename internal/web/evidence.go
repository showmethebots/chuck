package web

import (
	"bytes"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/showmethebots/chuck/internal/memory"
)

// PageCSP is the Content-Security-Policy on every dashboard page. Scripts,
// styles and images load only from chuck itself, so no inline script runs;
// the one script lives under /static/. base-uri, form-action and
// frame-ancestors are not covered by default-src, so they are set too.
// form-action also names GitHub: browsers hold a form's redirects to it,
// and Approve criteria answers its POST with a redirect to GitHub's
// authorize page (#104), which a form-action of 'self' alone refuses.
const PageCSP = "default-src 'self'; base-uri 'none'; form-action 'self' " + githubOrigin + "; frame-ancestors 'none'"

// githubOrigin is where the dashboard sends a browser to sign in.
const githubOrigin = "https://github.com"

// evidenceCSP is stricter: an evidence file is never a page of chuck's,
// so it loads nothing and, sandboxed, runs nothing even if a browser
// renders it.
const evidenceCSP = "default-src 'none'; sandbox"

// Page sets the page headers on every response next sends: PageCSP and
// nosniff. Every dashboard page is served through it.
func Page(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", PageCSP)
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// inlineEvidence is every type an evidence file may be shown as in the
// browser, keyed by what http.DetectContentType calls it. Anything else,
// SVG and HTML included, is a download.
var inlineEvidence = map[string]bool{
	"image/png":                 true,
	"image/jpeg":                true,
	"image/webp":                true,
	"text/plain; charset=utf-8": true,
}

// EvidenceType decides how content is served: its type, and whether a
// browser may show it inline. Evidence comes from a browser that ran a
// PR's own code, so the type the worker claimed is never consulted; the
// bytes are sniffed.
func EvidenceType(content []byte) (contentType string, inline bool) {
	sniffed := http.DetectContentType(content)
	if inlineEvidence[sniffed] && !looksLikeMarkup(content) {
		return sniffed, true
	}
	return "application/octet-stream", false
}

// looksLikeMarkup reports text whose first non-blank byte is '<'. The
// sniffer calls a bare <svg> with no XML prolog text/plain; nosniff would
// keep a browser from rendering it, but SVG and HTML are downloads
// whatever they sniff as.
func looksLikeMarkup(content []byte) bool {
	t := bytes.TrimLeft(bytes.TrimPrefix(content, []byte("\xef\xbb\xbf")), " \t\r\n\f")
	return len(t) > 0 && t[0] == '<'
}

// ServeEvidence writes one evidence file. Its type comes from
// EvidenceType, never from e.ContentType. Every response carries nosniff
// and a CSP that loads and runs nothing, inline or not.
func ServeEvidence(w http.ResponseWriter, e memory.Evidence, content []byte) {
	ct, inline := EvidenceType(content)
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	if name := evidenceFilename(e.Path); name != "" {
		if v := mime.FormatMediaType(disposition, map[string]string{"filename": name}); v != "" {
			disposition = v
		}
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Length", strconv.Itoa(len(content)))
	h.Set("Content-Security-Policy", evidenceCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

// evidenceFilename is the last element of a worker-supplied path, with
// control characters, quotes, invalid UTF-8 and Unicode format characters
// dropped. So it cannot break out of the header, and a right-to-left
// override cannot make "gnp.exe" read as a picture in a download prompt.
// Empty means no filename is offered.
func evidenceFilename(p string) string {
	name := path.Base(strings.ReplaceAll(p, `\`, "/"))
	if name == "." || name == "/" || name == ".." {
		return ""
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
			r == '"' || r == '\\' || r == utf8.RuneError {
			return -1
		}
		return r
	}, name)
	return name
}
