package powers

import (
	"encoding/json"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Line scanners. Each reads one line of a patch and returns names in a
// fixed shape: a lower-case host, an env name, a provider id, a scope.
// They are regular expressions on purpose: deterministic, explainable, and
// wrong in the safe direction (a false finding is a card, a missed one is
// a power nobody saw).

var (
	urlHost  = regexp.MustCompile(`(?i)\b(?:https?|wss?)://([a-z0-9.-]+)`)
	bareHost = regexp.MustCompile(`["']([a-z0-9-]+(?:\.[a-z0-9-]+)+)["']`)
	ipHost   = regexp.MustCompile(`^[0-9.]+$`)
	// knownTLD are the last labels a bare quoted name must end in to count
	// as a host, so "index.ts" or "v1.2" never does.
	knownTLD = map[string]bool{"com": true, "net": true, "org": true, "io": true, "dev": true, "app": true,
		"co": true, "ai": true, "cloud": true, "me": true, "us": true, "uk": true, "de": true, "fr": true,
		"ca": true, "au": true, "gov": true, "edu": true, "info": true, "biz": true, "xyz": true,
		"tech": true, "site": true, "online": true, "page": true, "tv": true, "gg": true, "so": true,
		"to": true, "la": true, "ly": true, "eu": true, "in": true, "jp": true, "nl": true}
	// ignoredHost are names no change calls out to: reserved for examples
	// and tests (RFC 2606), loopback, and XML and schema namespaces.
	ignoredHost = map[string]bool{"localhost": true, "127.0.0.1": true, "0.0.0.0": true, "www.w3.org": true,
		"w3.org": true, "json-schema.org": true, "schemas.xmlsoap.org": true, "purl.org": true}
	ignoredSuffix = []string{".example", ".test", ".invalid", ".localhost", ".local", "example.com", "example.net", "example.org"}
)

// hostsIn are the hosts a line names: in a URL, and when bare is set (a
// config file) as a quoted name ending in a known top-level domain.
func hostsIn(text string, bare bool) []string {
	var out []string
	add := func(h string) {
		h = strings.TrimRight(strings.ToLower(h), ".")
		if h == "" || ignoredHost[h] || !strings.Contains(h, ".") {
			return
		}
		for _, s := range ignoredSuffix {
			if h == strings.TrimPrefix(s, ".") || strings.HasSuffix(h, s) {
				return
			}
		}
		if !ipHost.MatchString(h) && !hostRe.MatchString(h) {
			return
		}
		out = append(out, h)
	}
	for _, m := range urlHost.FindAllStringSubmatch(text, -1) {
		add(m[1])
	}
	if bare {
		for _, m := range bareHost.FindAllStringSubmatch(strings.ToLower(text), -1) {
			h := m[1]
			last := h[strings.LastIndex(h, ".")+1:]
			if knownTLD[last] {
				add(h)
			}
		}
	}
	return out
}

var envPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bos\.(?:Getenv|LookupEnv)\(\s*"([A-Za-z_][A-Za-z0-9_]*)"`),
	regexp.MustCompile(`\bprocess\.env\.([A-Za-z_][A-Za-z0-9_]*)`),
	regexp.MustCompile(`\bprocess\.env\[\s*["'\x60]([A-Za-z_][A-Za-z0-9_]*)["'\x60]\s*\]`),
	regexp.MustCompile(`\bimport\.meta\.env\.([A-Za-z_][A-Za-z0-9_]*)`),
	// Workers and Hono read secrets and bindings as env.NAME / c.env.NAME.
	regexp.MustCompile(`\benv\.([A-Z][A-Z0-9_]+)\b`),
	regexp.MustCompile(`\bos\.environ(?:\.get\(|\[)\s*["']([A-Za-z_][A-Za-z0-9_]*)["']`),
	regexp.MustCompile(`\bDeno\.env\.get\(\s*["']([A-Za-z_][A-Za-z0-9_]*)["']`),
}

// commonEnv are variables every process has: reading one grants nothing.
var commonEnv = map[string]bool{"NODE_ENV": true, "CI": true, "HOME": true, "PATH": true, "PWD": true,
	"USER": true, "TMPDIR": true, "TZ": true, "LANG": true, "TERM": true, "SHELL": true, "PORT": true, "DEBUG": true}

// envReads are the environment variables, secrets and bindings a line reads.
func envReads(text string) []string {
	var out []string
	for _, re := range envPatterns {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			out = append(out, m[1])
		}
	}
	return out
}

// sendProviders are the ways code sends a message or charges money, by the
// id a charter's sends list uses.
var sendProviders = []struct {
	id string
	re *regexp.Regexp
}{
	{"resend", regexp.MustCompile(`(?i)api\.resend\.com|\bnew Resend\(|` + imports("resend"))},
	{"sendgrid", regexp.MustCompile(`(?i)api\.sendgrid\.com|@sendgrid/`)},
	{"mailgun", regexp.MustCompile(`(?i)api\.(?:eu\.)?mailgun\.net|` + imports(`mailgun(?:\.js)?`))},
	{"postmark", regexp.MustCompile(`(?i)api\.postmarkapp\.com|` + imports("postmark"))},
	{"ses", regexp.MustCompile(`\bSend(?:Raw)?EmailCommand\b|\.sendEmail\(|@aws-sdk/client-sesv?2?`)},
	{"mailchannels", regexp.MustCompile(`(?i)api\.mailchannels\.net`)},
	{"cloudflare-email", regexp.MustCompile(`\bnew EmailMessage\(|["']cloudflare:email["']`)},
	{"smtp", regexp.MustCompile(`(?i)\bnodemailer\b|"net/smtp"|\bsmtp\.SendMail\(|\bsmtplib\b`)},
	{"twilio", regexp.MustCompile(`(?i)api\.twilio\.com|` + imports("twilio"))},
	{"stripe", regexp.MustCompile(`(?i)api\.stripe\.com|\bnew Stripe\(|stripe-go|` + imports("stripe"))},
	{"paddle", regexp.MustCompile(`(?i)api\.paddle\.com|@paddle/`)},
	{"lemonsqueezy", regexp.MustCompile(`(?i)api\.lemonsqueezy\.com|@lemonsqueezy/`)},
	{"paypal", regexp.MustCompile(`(?i)api(?:-m)?\.(?:sandbox\.)?paypal\.com|@paypal/`)},
	{"slack", regexp.MustCompile(`(?i)hooks\.slack\.com|chat\.postMessage|slack\.com/api/chat`)},
	{"discord", regexp.MustCompile(`(?i)discord(?:app)?\.com/api/webhooks`)},
	{"webpush", regexp.MustCompile(`(?i)` + imports("web-push") + `|\bwebpush\b|\bsendNotification\(|web\.push\.apple\.com|fcm\.googleapis\.com|push\.services\.mozilla\.com|notify\.windows\.com`)},
	{"webhook", regexp.MustCompile(`(?i)\b(?:send|post|deliver|dispatch|fire)_?webhooks?\b|\bwebhooks?_?(?:send|post|deliver|dispatch)`)},
}

// imports matches a JavaScript import or require of a package.
func imports(pkg string) string {
	return `(?:\bfrom|\brequire\(|\bimport)\s*["']` + pkg + `["']`
}

// sendsIn are the providers a line sends or charges through.
func sendsIn(text string) []string {
	var out []string
	for _, p := range sendProviders {
		if p.re.MatchString(text) {
			out = append(out, p.id)
		}
	}
	return out
}

var (
	scopeKey   = regexp.MustCompile(`(?i)\bscopes?["']?\s*[:=]\s*(.*)$`)
	quoted     = regexp.MustCompile("[\"'`]([^\"'`]{1,200})[\"'`]")
	scopeParam = regexp.MustCompile(`[?&]scope=([^&"'\s#]+)`)
	scopeValue = regexp.MustCompile(`^[A-Za-z0-9:._/+-]{1,100}$`)
)

// scopesIn are the OAuth scopes or permissions a line asks for: the quoted
// values after a scope or scopes key, and a URL's scope parameter.
func scopesIn(text string) []string {
	var out []string
	split := func(s string) {
		for _, v := range strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' || r == '+' }) {
			if scopeValue.MatchString(v) {
				out = append(out, v)
			}
		}
	}
	if m := scopeKey.FindStringSubmatch(text); m != nil {
		for _, q := range quoted.FindAllStringSubmatch(m[1], -1) {
			split(q[1])
		}
	}
	for _, m := range scopeParam.FindAllStringSubmatch(text, -1) {
		if v, err := url.QueryUnescape(m[1]); err == nil {
			split(v)
		}
	}
	return out
}

var (
	// A quote that never closes takes the rest of its line: looking for its
	// end again from each quote after it takes hours on a long line.
	npmLockToken = regexp.MustCompile(`"(?:[^"\\]|\\.)*"?|[{}\[\],:]|[^\s"{}\[\],:]+`)
	npmLockName  = regexp.MustCompile(`^(?:.*/)?node_modules/((?:@[^/]+/)?[^/]+)$`)
	pnpmLockKey  = regexp.MustCompile(`^  ['"]?(/?)((?:@[^/@\s'"]+/)?[^@\s'"/]+)@[^\s'"]*['"]?:\s*$`)
	pnpmVersion  = regexp.MustCompile(`^\s{0,2}['"]?lockfileVersion['"]?\s*:\s*['"]?([0-9]*)`)
	pnpmTopKey   = regexp.MustCompile(`^\s{0,2}\S`)
	pnpmBuild    = regexp.MustCompile(`^(.*?)\brequiresBuild['"]?\s*:(.*)$`)
	// An escape in a key, a key in two parts, an anchor, an alias, a tag or
	// a merge.
	pnpmOdd = regexp.MustCompile(`"(?:[^"\\]|\\.)*\\(?:[^"\\]|\\.)*"\s*:|^\s*\?(?:\s|$)|(?:^|:|-|,|\{|\[)\s*[&*!][^\s'"]|<<['"]?\s*:`)
)

// lockfile finds packages a lockfile change marks as running install
// scripts. A script is credited to a package only when the lines between
// say it is that package's: a name the charter allows must not cover for
// another. The lines are read as they were and as they are now, since a
// script's own line can stay while the package around it changes.
func (s *scan) lockfile(p string, lines []line) {
	odd := func(at int, note string) {
		s.add(Finding{Kind: KindUnread, What: p, File: p, Line: lines[at].num, Note: note})
	}
	read, npm := npmLock, path.Base(p) != "pnpm-lock.yaml"
	if !npm {
		read = pnpmLock
	}
	was, now := read(lines, '+', func(int, string) {}), read(lines, '-', odd)
	script := func(at int, name, note string) {
		what := name
		if what == "" {
			what, note = p, note+"; chuck could not tell which"
		}
		s.add(Finding{Kind: KindInstallScript, What: what, File: p, Line: lines[at].num, Note: note})
	}
	said := map[string]bool{}
	for _, at := range slices.Sorted(maps.Keys(now.scripts)) {
		name := now.scripts[at]
		if old, ok := was.scripts[at]; !ok || old != name {
			script(at, name, "a package in this lockfile runs an install script")
			said[name] = true
		}
	}
	for _, at := range slices.Sorted(maps.Keys(now.strange)) {
		if !was.strange[at] {
			odd(at, "a key here is not one npm writes, and npm may act on it")
		}
	}
	fresh := len(lines) > 0 && lines[0].num == 1 && !slices.ContainsFunc(lines, func(l line) bool { return l.op != '+' })
	if npm && now.version == "" && (fresh || was.version != "") {
		odd(0, "npm reads a lockfile of no version without its install script marks")
	}
	// A hunk that stops inside a package it changed the name of, or joined
	// to another, does not show the rest.
	for h, e := range now.ends {
		if e.name != was.ends[h].name && !said[e.name] {
			script(e.at, e.name, "a new package in this lockfile may run an install script: the change does not show all of it")
		}
	}
	for _, at := range slices.Sorted(maps.Keys(now.unmarked)) {
		if name := now.unmarked[at]; lines[at].op == '+' && !said[name] {
			script(at, name, "a new package or version, which may run an install script: a pnpm lockfile of version 9 does not say")
			said[name] = true
		}
	}
}

// lockView is one side of a lockfile's change: the package each line that
// marks a script is in, by the line's index, and the one each hunk stops in.
// The name is "" when the hunk does not show it.
type lockView struct {
	scripts map[int]string
	ends    []lockEntry
	// strange is the lines with a key npm does not write where it stands,
	// and version the file's own lockfileVersion, "" when none is shown.
	strange map[int]bool
	version string
	// unmarked is the packages a pnpm lockfile lists the way version 9 does,
	// which has no install script marks.
	unmarked map[int]string
}

type lockEntry struct {
	name string
	at   int // the line its name is on
	// direct is whether its keys are the package's own, not those of an
	// object inside it.
	direct bool
}

// npmEntryKeys is what npm writes about a package in a lockfile. npm takes an
// entry as the package's own package.json, so any other key could be one it
// acts on.
var npmEntryKeys = map[string]bool{"version": true, "resolved": true, "integrity": true, "name": true, "link": true,
	"dev": true, "optional": true, "devOptional": true, "peer": true, "inBundle": true, "extraneous": true,
	"hasInstallScript": true, "hasShrinkwrap": true, "bin": true, "license": true, "engines": true, "os": true,
	"cpu": true, "libc": true, "funding": true, "deprecated": true, "workspaces": true, "ideallyInert": true,
	"dependencies": true, "devDependencies": true, "optionalDependencies": true, "acceptDependencies": true,
	"peerDependencies": true, "peerDependenciesMeta": true, "bundleDependencies": true, "bundledDependencies": true}

// npmLock reads the lines as JSON, but for those of one op: an entry is the
// braces its name opens.
func npmLock(lines []line, skip byte, odd func(int, string)) lockView {
	type token struct {
		text string
		at   int
	}
	out := lockView{scripts: map[int]string{}, strange: map[int]bool{}}
	hunk := func(toks []token, first int) {
		// A hunk from the file's first line shows how deep each key is.
		top := false
		if first == 0 {
			i := slices.IndexFunc(lines, func(l line) bool { return l.num > 0 })
			top = i >= 0 && lines[i].num == 1
		}
		var open []lockEntry
		in := func() lockEntry {
			if len(open) == 0 {
				return lockEntry{at: first}
			}
			return open[len(open)-1]
		}
		name, named := "", first
		for i, t := range toks {
			switch t.text[0] {
			case '"':
				named = t.at
				if json.Unmarshal([]byte(t.text), &name) != nil {
					name = ""
				}
				if i+1 >= len(toks) || toks[i+1].text != ":" {
					continue
				}
				value := ""
				if i+2 < len(toks) {
					value = toks[i+2].text
				}
				switch {
				case name == "hasInstallScript" && value != "false":
					out.scripts[t.at] = in().name
				case name == "scripts" && !strings.HasPrefix(value, `"`), in().direct && !npmEntryKeys[name]:
					out.strange[t.at] = true
				case name == "lockfileVersion" && (!top || len(open) == 1):
					if top || lines[t.at].op == '-' {
						out.version = value
					}
					if value != "2" && value != "3" || !top && lines[t.at].op == '+' {
						odd(t.at, "npm reads a lockfile of another version without its install script marks")
					}
				}
			case ':':
			case '{':
				e := lockEntry{at: named}
				if m := npmLockName.FindStringSubmatch(name); m != nil {
					e.name, e.direct = m[1], true
				} else if len(open) > 0 && name != "" && !strings.Contains(name, "/") {
					e = in() // an object inside an entry, such as engines
					e.direct = false
				}
				open = append(open, e)
				name = ""
			case '}':
				if len(open) > 0 {
					open = open[:len(open)-1]
				}
				name = ""
			default:
				name = ""
			}
		}
		out.ends = append(out.ends, in())
	}
	var toks []token
	first := 0
	for i, l := range lines {
		if l.first && i > 0 {
			hunk(toks, first)
			toks, first = nil, i
		}
		if l.op == skip {
			continue
		}
		for _, t := range npmLockToken.FindAllString(l.text, -1) {
			toks = append(toks, token{t, i})
		}
	}
	hunk(toks, first)
	return out
}

// pnpmLock reads the lines as pnpm writes them, but for those of one op: a
// package is a key two spaces in. YAML can say the same in other ways, which
// are named instead.
func pnpmLock(lines []line, skip byte, odd func(int, string)) lockView {
	out := lockView{scripts: map[int]string{}, unmarked: map[int]string{}}
	var in lockEntry
	ended := false // by a blank line, after which pnpm writes another package
	end := func() {
		if ended {
			in.name = ""
		}
		out.ends = append(out.ends, in)
	}
	for i, l := range lines {
		if l.first {
			if i > 0 {
				end()
			}
			in, ended = lockEntry{at: i}, false
		}
		if l.op == skip {
			continue
		}
		if l.op == '+' && pnpmOdd.MatchString(l.text) {
			odd(i, "a line here is not written the way pnpm writes one")
		}
		if m := pnpmVersion.FindStringSubmatch(l.text); m != nil && l.op == '+' && (len(m[1]) != 1 || m[1] > "6") {
			odd(i, "pnpm reads a lockfile of this version without install script marks")
		}
		if m := pnpmLockKey.FindStringSubmatch(l.text); m != nil {
			in, ended = lockEntry{name: m[2], at: i}, false
			if m[1] == "" {
				out.unmarked[i] = m[2]
			}
			continue
		}
		if pnpmTopKey.MatchString(l.text) {
			in, ended = lockEntry{at: i}, false
		}
		ended = ended || strings.TrimSpace(l.text) == ""
		m := pnpmBuild.FindStringSubmatch(l.text)
		if m == nil {
			continue
		}
		switch strings.TrimSpace(m[2]) {
		case "false":
		case "":
			odd(i, "a value here is not on its key's line, where pnpm writes it")
		default:
			out.scripts[i] = in.name
			if strings.Trim(m[1], `'" `) != "" { // an entry on one line
				out.scripts[i] = ""
			}
		}
	}
	end()
	return out
}

var (
	tomlSection = regexp.MustCompile(`^\s*\[\[?\s*([A-Za-z0-9_.-]+)\s*\]\]?\s*$`)
	tomlKey     = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	tomlBinding = regexp.MustCompile(`^\s*binding\s*=\s*["']([A-Za-z_][A-Za-z0-9_]*)["']`)
	tomlCrons   = regexp.MustCompile(`^\s*crons\s*=\s*\[(.*)\]`)
	tomlRoute   = regexp.MustCompile(`^\s*(?:pattern|route)\s*=\s*["']([^"']{1,200})["']`)
)

// wranglerTOMLVars records the plain vars a wrangler.toml patch shows, so
// reading one is not counted as reading a secret.
func (s *scan) wranglerTOMLVars(lines []line) {
	section := ""
	for _, l := range lines {
		if m := tomlSection.FindStringSubmatch(l.text); m != nil {
			section = m[1]
			continue
		}
		if l.op == '-' || (section != "vars" && !strings.HasSuffix(section, ".vars")) {
			continue
		}
		if m := tomlKey.FindStringSubmatch(l.text); m != nil {
			s.plainVars[m[1]] = true
		}
	}
}

// wranglerTOML finds new bindings, crons and routes in a wrangler.toml
// patch. It reads only the patch: chuck has no TOML parser, and a missed
// line errs toward a finding only for what it does match.
func (s *scan) wranglerTOML(p string, lines []line) {
	for _, l := range lines {
		if l.op != '+' {
			continue
		}
		if m := tomlBinding.FindStringSubmatch(l.text); m != nil {
			s.add(Finding{Kind: KindEnv, What: m[1], File: p, Line: l.num, Note: "new binding"})
		}
		if m := tomlCrons.FindStringSubmatch(l.text); m != nil {
			for _, q := range quoted.FindAllStringSubmatch(m[1], -1) {
				s.add(Finding{Kind: KindTrigger, What: q[1], File: p, Line: l.num, Note: "new cron"})
			}
		}
		if m := tomlRoute.FindStringSubmatch(l.text); m != nil {
			s.add(Finding{Kind: KindTrigger, What: m[1], File: p, Line: l.num, Note: "new route"})
		}
	}
}
