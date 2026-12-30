package powers

import (
	"encoding/json"
	"net/url"
	"path"
	"regexp"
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
	npmLockToken = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|[{}\[\],:]|[^\s"{}\[\],:]+`)
	npmLockName  = regexp.MustCompile(`^(?:.*/)?node_modules/((?:@[^/]+/)?[^/]+)$`)
	pnpmLockKey  = regexp.MustCompile(`^\s{2,4}['"]?/?((?:@[^/@\s'"]+/)?[^@\s'"/]+)@[^\s'"]*['"]?:\s*$`)
	pnpmTopKey   = regexp.MustCompile(`^\s{0,2}\S`)
	pnpmBuild    = regexp.MustCompile(`^(\s*)(.*?)\brequiresBuild['"]?\s*:\s*(\S*)`)
)

// lockfile finds packages a lockfile change marks as running install
// scripts. A script is credited to a package only when the lines between
// say it is that package's: a name the charter allows must not cover for
// another.
func (s *scan) lockfile(p string, lines []line) {
	script := func(l line, current string) {
		what, note := current, "a package in the lockfile runs an install script"
		if what == "" {
			what, note = p, "a package in this lockfile runs an install script; chuck could not tell which"
		}
		s.add(Finding{Kind: KindInstallScript, What: what, File: p, Line: l.num, Note: note})
	}
	if path.Base(p) == "pnpm-lock.yaml" {
		pnpmLock(lines, script)
	} else {
		npmLock(lines, script)
	}
}

// npmLock reads the lines as JSON: an entry is the braces its name opens.
func npmLock(lines []line, script func(line, string)) {
	current, last := "", "" // the package whose braces these are, and the last string
	for _, l := range lines {
		if l.first {
			// What this line belongs to may be outside the hunk.
			current, last = "", ""
		}
		if l.op == '-' {
			continue
		}
		toks := npmLockToken.FindAllString(l.text, -1)
		for i, t := range toks {
			switch t[0] {
			case '"':
				if json.Unmarshal([]byte(t), &last) != nil {
					last = ""
				}
				no := i+2 < len(toks) && toks[i+1] == ":" && toks[i+2] == "false"
				if last == "hasInstallScript" && l.op == '+' && !no {
					script(l, current)
				}
			case ':':
			case '{':
				current = ""
				if m := npmLockName.FindStringSubmatch(last); m != nil {
					current = m[1]
				}
				last = ""
			case '}':
				current, last = "", ""
			default:
				last = ""
			}
		}
	}
}

func pnpmLock(lines []line, script func(line, string)) {
	current := ""
	for _, l := range lines {
		if l.first {
			current = ""
		}
		if l.op == '-' {
			continue
		}
		if m := pnpmLockKey.FindStringSubmatch(l.text); m != nil {
			current = m[1]
			continue
		}
		if pnpmTopKey.MatchString(l.text) {
			current = ""
		}
		if m := pnpmBuild.FindStringSubmatch(l.text); m != nil && l.op == '+' && m[3] != "false" {
			if strings.Trim(m[2], `'"`) != "" { // an entry on one line
				current = ""
			}
			script(l, current)
		}
	}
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
