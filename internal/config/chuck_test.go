package config

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validChuck = `
humans:
  - id: 1234567
apps:
  - owner: showmethebots
    app_id: ${GITHUB_APP_ID}
    private_key: ${GITHUB_APP_PRIVATE_KEY}
    oauth_client_id: ${GITHUB_OAUTH_CLIENT_ID}
    oauth_client_secret: ${GITHUB_OAUTH_CLIENT_SECRET}
workers:
  fly_app: chuck-workers
  image: registry.fly.io/chuck-workers:sha-abc
  wall_clock_ceiling: 4h
spend:
  monthly_usd: 100
  per_repo_monthly_usd: 60
tick: 30m
webhook_retention: 720h
code_owner: clark
`

func testKey(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func envMap(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestShippedChuckConfigParses(t *testing.T) {
	if _, err := LoadChuck("../../config"); err != nil {
		t.Fatal(err)
	}
}

// The spec's loop.json example names the models a repo starts on; the
// shipped prices must cover them, or every launch on them escalates.
func TestShippedPricesCoverTheSpecExample(t *testing.T) {
	c, err := LoadChuck("../../config")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("testdata/loop/valid/spec-example.json")
	if err != nil {
		t.Fatal(err)
	}
	l, err := ParseLoop(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Models) == 0 {
		t.Fatal("the spec example names no models")
	}
	for stage, model := range l.Models {
		if _, ok := c.Spend.PriceFor(model); !ok {
			t.Errorf("models.%s %q has no price in config/chuck.yaml", stage, model)
		}
	}
}

func TestParseChuckValid(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck))
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsHuman(1234567) || c.IsHuman(1) {
		t.Errorf("IsHuman wrong")
	}
	if c.Tick.Std().Minutes() != 30 {
		t.Errorf("tick = %v", c.Tick)
	}
}

func TestParseChuckUnknownField(t *testing.T) {
	_, err := ParseChuck([]byte(validChuck + "slack: {}\n"))
	if err == nil || !strings.Contains(err.Error(), "slack") {
		t.Fatalf("err = %v, want unknown field slack", err)
	}
}

func TestParseChuckReportsEveryProblem(t *testing.T) {
	bad := `
humans:
  - id: 0
  - id: 5
  - id: 5
apps:
  - owner: ""
    app_id: "12x"
    private_key: "-----BEGIN RSA PRIVATE KEY-----"
    oauth_client_id: "$OOPS"
    oauth_client_secret: "plain-secret"
workers:
  fly_app: ""
  image: ""
  wall_clock_ceiling: 0s
spend:
  monthly_usd: 50
  per_repo_monthly_usd: 60
tick: 10s
webhook_retention: 1h
`
	_, err := ParseChuck([]byte(bad))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		"humans[0].id", "humans[2].id: 5 is listed twice", "apps[0].owner",
		"apps[0].app_id: want a positive integer", "apps[0].private_key: must be a ${VAR}",
		"apps[0].oauth_client_id: \"$OOPS\"", "apps[0].oauth_client_secret: must be a ${VAR}",
		"workers.fly_app", "workers.image", "workers.wall_clock_ceiling",
		"per_repo_monthly_usd: 60 is above", "tick", "webhook_retention",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
	// The pasted key must not be echoed back.
	if strings.Contains(err.Error(), "BEGIN RSA") || strings.Contains(err.Error(), "plain-secret") {
		t.Errorf("error quotes a secret value:\n%v", err)
	}
}

func TestParseChuckRequiresHumansAppsAndCaps(t *testing.T) {
	_, err := ParseChuck([]byte("workers: {fly_app: a, image: b, wall_clock_ceiling: 1h}\ntick: 1m\nwebhook_retention: 24h\n"))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"humans: at least one", "apps: at least one", "spend.monthly_usd", "spend.per_repo_monthly_usd"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
}

func TestResolve(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck))
	if err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	r, err := c.Resolve(envMap(map[string]string{
		"GITHUB_APP_ID": "42", "GITHUB_APP_PRIVATE_KEY": key,
		"GITHUB_OAUTH_CLIENT_ID": "Iv1.abc", "GITHUB_OAUTH_CLIENT_SECRET": "s3cret",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if r.Apps[0].AppID != "42" || r.Apps[0].PrivateKey != key || r.Apps[0].OAuthClientSecret != "s3cret" {
		t.Errorf("resolved = %+v", r.Apps[0])
	}
	if c.Apps[0].AppID != "${GITHUB_APP_ID}" {
		t.Errorf("Resolve changed the original: %q", c.Apps[0].AppID)
	}
}

func TestResolveReportsEveryUnsetVar(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Resolve(envMap(nil))
	if err == nil {
		t.Fatal("no error")
	}
	for _, v := range []string{"GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_OAUTH_CLIENT_ID", "GITHUB_OAUTH_CLIENT_SECRET"} {
		if !strings.Contains(err.Error(), v+" is not set") {
			t.Errorf("error does not name %s:\n%v", v, err)
		}
	}
}

func TestResolveChecksValues(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Resolve(envMap(map[string]string{
		"GITHUB_APP_ID": "abc", "GITHUB_APP_PRIVATE_KEY": "not a key",
		"GITHUB_OAUTH_CLIENT_ID": "x", "GITHUB_OAUTH_CLIENT_SECRET": "y",
	}))
	if err == nil || !strings.Contains(err.Error(), "app_id: want a positive integer") ||
		!strings.Contains(err.Error(), "private_key: not a PEM-encoded private key") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "not a key\"") {
		t.Errorf("error quotes the private key value: %v", err)
	}
}

// YAML accepts .nan and .inf; a cap that compares false against everything
// would be no cap at all.
func TestSpendCapsRejectNaNAndInf(t *testing.T) {
	for _, v := range []string{".nan", ".inf"} {
		y := strings.Replace(validChuck, "monthly_usd: 100", "monthly_usd: "+v, 1)
		y = strings.Replace(y, "per_repo_monthly_usd: 60", "per_repo_monthly_usd: "+v, 1)
		_, err := ParseChuck([]byte(y))
		if err == nil || !strings.Contains(err.Error(), "spend.monthly_usd") || !strings.Contains(err.Error(), "spend.per_repo_monthly_usd") {
			t.Errorf("%s: err = %v", v, err)
		}
	}
}

func TestSpendPrices(t *testing.T) {
	y := strings.Replace(validChuck, "per_repo_monthly_usd: 60", `per_repo_monthly_usd: 60
  prices:
    claude-test: {input: 2, output: 10, cache_write: 2.5, cache_read: 0.2}
    claude-test-long: {input: 4, output: 20}`, 1)
	c, err := ParseChuck([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]float64{"claude-test": 2, "claude-test-20260101": 2, "claude-test-long-1": 4} {
		p, ok := c.Spend.PriceFor(model)
		if !ok || p.Input != want {
			t.Errorf("PriceFor(%q) = %+v, %v; want input %v", model, p, ok, want)
		}
	}
	if _, ok := c.Spend.PriceFor("claude-testing"); ok {
		t.Error("claude-testing matched claude-test without a dash")
	}
	if got := (Price{Input: 2, Output: 10, CacheWrite: 2.5, CacheRead: 0.2}).USD(1e6, 1e5, 1e6, 1e6); got != 2+1+2.5+0.2 {
		t.Errorf("USD = %v", got)
	}

	bad := strings.Replace(validChuck, "per_repo_monthly_usd: 60", `per_repo_monthly_usd: 60
  prices:
    claude-a: {input: .nan, output: 1}
    claude-b: {input: 1, output: 0, cache_read: -1}`, 1)
	_, err = ParseChuck([]byte(bad))
	for _, want := range []string{"spend.prices.claude-a.input", "spend.prices.claude-b: input and output", "spend.prices.claude-b.cache_read"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to mention %q", err, want)
		}
	}
}

const validBuilders = `
builders:
  - name: tinker
    app_id: 101
    bot_id: 9001
    branch_prefix: tinker/
  - name: forge-2
    app_id: 102
    bot_id: 9002
    branch_prefix: bots/forge/
`

func TestBuildersParse(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck + validBuilders))
	if err != nil {
		t.Fatal(err)
	}
	b, ok := c.Builder("forge-2")
	if !ok || b.AppID != 102 || b.BotID != 9002 || b.BranchPrefix != "bots/forge/" {
		t.Errorf("Builder(forge-2) = %+v, %v", b, ok)
	}
	if _, ok := c.Builder("nobody"); ok {
		t.Error("Builder found a name that is not listed")
	}
	r, err := c.Resolve(envMap(map[string]string{
		"GITHUB_APP_ID": "1", "GITHUB_APP_PRIVATE_KEY": testKey(t),
		"GITHUB_OAUTH_CLIENT_ID": "x", "GITHUB_OAUTH_CLIENT_SECRET": "y",
	}))
	if err != nil {
		t.Fatal(err)
	}
	r.Builders[0].Name = "changed"
	if c.Builders[0].Name != "tinker" {
		t.Error("Resolve's copy shares builders with the original")
	}
}

func TestNoBuildersIsValid(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Builders) != 0 {
		t.Errorf("builders = %v", c.Builders)
	}
}

func TestBuilderProblemsReportedTogether(t *testing.T) {
	bad := `
builders:
  - name: Tinker
    app_id: 0
    bot_id: 0
    branch_prefix: tinker
  - name: twin
    app_id: 5
    bot_id: 1234567
    branch_prefix: loop/twin/
  - name: twin
    app_id: 5
    bot_id: 77
    branch_prefix: a/
  - name: nested
    app_id: 6
    bot_id: 78
    branch_prefix: a/b/
  - name: dots
    app_id: 7
    bot_id: 79
    branch_prefix: x/../
  - name: hidden
    app_id: 8
    bot_id: 77
    branch_prefix: .h/
  - name: all
    app_id: 9
    bot_id: 80
    branch_prefix: l
`
	_, err := ParseChuck([]byte(validChuck + bad))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		`builders[0].name: want lowercase`,
		`builders[0].app_id: want a GitHub App id`,
		`builders[0].bot_id: want the numeric id`,
		`builders[0].branch_prefix: want a branch path`,
		`builders[1].bot_id: 1234567 is also in humans`,
		`builders[2].name: "twin" is listed twice`,
		`builders[2].app_id: 5 is listed before with bot_id 1234567`,
		`builders[3].branch_prefix: "a/b/" overlaps builders[2]'s "a/"`,
		`builders[4].branch_prefix: want a branch path`,
		`builders[5].bot_id: 77 is listed before with app_id 5`,
		`builders[5].branch_prefix: want a branch path`,
		`builders[6].branch_prefix: want a branch path`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s:\n%v", want, err)
		}
	}
}

func TestIssueAuthorProblemsReportedTogether(t *testing.T) {
	bad := `
builders:
  - name: tinker
    app_id: 5
    bot_id: 77
    branch_prefix: tinker/
issue_authors: [0, 343315853, 343315853, 1234567, 77]
`
	_, err := ParseChuck([]byte(validChuck + bad))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		`issue_authors[0]: want the numeric id`,
		`issue_authors[2]: 343315853 is listed twice`,
		`issue_authors[3]: 1234567 is in humans already`,
		`issue_authors[4]: 77 is a builder's bot`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "issue_authors[1]") {
		t.Errorf("a good id was refused:\n%v", err)
	}
}

func TestOneAppCarriesSeveralBuilders(t *testing.T) {
	shared := `
builders:
  - {name: usher, app_id: 5, bot_id: 77, branch_prefix: builders/usher/}
  - {name: tinker, app_id: 5, bot_id: 77, branch_prefix: builders/tinker/}
`
	c, err := ParseChuck([]byte(validChuck + shared))
	if err != nil {
		t.Fatalf("one App under two names, apart by prefix: %v", err)
	}
	if err := c.CheckLoop(&Loop{Builders: []string{"tinker"}}); err != nil {
		t.Errorf("a loop naming one of them: %v", err)
	}
	for name, bad := range map[string]struct{ yaml, want string }{
		"same prefix": {`
builders:
  - {name: usher, app_id: 5, bot_id: 77, branch_prefix: builders/}
  - {name: tinker, app_id: 5, bot_id: 77, branch_prefix: builders/tinker/}
`, `builders[1].branch_prefix: "builders/tinker/" overlaps builders[0]'s "builders/"`},
		"another bot": {`
builders:
  - {name: usher, app_id: 5, bot_id: 77, branch_prefix: builders/usher/}
  - {name: tinker, app_id: 5, bot_id: 78, branch_prefix: builders/tinker/}
`, `builders[1].app_id: 5 is listed before with bot_id 77`},
		"another App": {`
builders:
  - {name: usher, app_id: 5, bot_id: 77, branch_prefix: builders/usher/}
  - {name: tinker, app_id: 6, bot_id: 77, branch_prefix: builders/tinker/}
`, `builders[1].bot_id: 77 is listed before with app_id 5`},
		"self_start": {`
builders:
  - {name: usher, app_id: 5, bot_id: 77, branch_prefix: builders/usher/}
  - {name: tinker, app_id: 5, bot_id: 77, branch_prefix: builders/tinker/, self_start: true}
`, `builders[1].self_start: App 5 carries more than one builder`},
	} {
		_, err := ParseChuck([]byte(validChuck + bad.yaml))
		if err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: err = %v, want %q", name, err, bad.want)
		}
	}
}

func TestTooManyBuilders(t *testing.T) {
	var b strings.Builder
	b.WriteString("builders:\n")
	for i := range MaxBuilders + 1 {
		fmt.Fprintf(&b, "  - {name: b%d, app_id: %d, bot_id: %d, branch_prefix: b%d/}\n", i, i+1, i+1000, i)
	}
	_, err := ParseChuck([]byte(validChuck + b.String()))
	if err == nil || !strings.Contains(err.Error(), "builders: at most") {
		t.Errorf("err = %v", err)
	}
}

func TestCheckLoopRefusesUnknownBuilders(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck + validBuilders))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckLoop(&Loop{Builders: []string{"tinker", "forge-2"}}); err != nil {
		t.Errorf("known builders: %v", err)
	}
	if err := c.CheckLoop(&Loop{}); err != nil {
		t.Errorf("no builders: %v", err)
	}
	err = c.CheckLoop(&Loop{Builders: []string{"tinker", "ghost", "spook"}})
	if err == nil || !strings.Contains(err.Error(), `builders[1]: "ghost"`) || !strings.Contains(err.Error(), `builders[2]: "spook"`) {
		t.Errorf("err = %v", err)
	}
}

func TestBuilderSelfStart(t *testing.T) {
	c, err := ParseChuck([]byte(validChuck + validBuilders + "    self_start: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := c.Builder("tinker"); b.SelfStart {
		t.Error("self_start set on the first builder")
	}
	if b, _ := c.Builder("forge-2"); !b.SelfStart {
		t.Error("self_start: true not read")
	}
	// Off unless asked for.
	if c, err = ParseChuck([]byte(validChuck + validBuilders)); err != nil {
		t.Fatal(err)
	}
	for _, b := range c.Builders {
		if b.SelfStart {
			t.Errorf("%s starts its own work by default", b.Name)
		}
	}
	// A value that is not a boolean is refused, not read as true.
	if _, err := ParseChuck([]byte(validChuck + validBuilders + "    self_start: sometimes\n")); err == nil {
		t.Error("self_start: sometimes accepted")
	}
}

func TestCodeOwner(t *testing.T) {
	dir := "../../config"
	b, err := os.ReadFile(filepath.Join(dir, "chuck.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for owner, ok := range map[string]bool{"cwinters8": true, "acme/platform": true, "": false, "\"@clark\"": false, "@clark": false, "two words": false, "-clark": false, strings.Repeat("a", 40): false} {
		tmp := t.TempDir()
		doc := strings.Replace(string(b), "code_owner: cwinters8", "code_owner: "+owner, 1)
		if err := os.WriteFile(filepath.Join(tmp, "chuck.yaml"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadChuck(tmp)
		if ok != (err == nil) || !ok && !strings.Contains(err.Error(), "code_owner") {
			t.Errorf("%q: %v", owner, err)
		}
	}
	// Missing altogether, and beside another mistake: both are reported.
	doc := strings.Replace(string(b), "code_owner: cwinters8", "tick: 1s", 1)
	doc = strings.Replace(doc, "\ntick: 30m", "", 1)
	_, err = ParseChuck([]byte(doc))
	if err == nil || !strings.Contains(err.Error(), "code_owner: required") || !strings.Contains(err.Error(), "tick: required") {
		t.Errorf("missing, with a bad tick: %v", err)
	}
}

func TestWardenConfig(t *testing.T) {
	const good = "warden:\n  model: gpt-x\n  effort: high\n  monthly_usd: 5\n  price: {input: 8, output: 40, cache_write: 10, cache_read: 0.4}\n"
	c, err := ParseChuck([]byte(validChuck + good))
	if err != nil || c.Warden == nil || c.Warden.Price.Output != 40 {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err = ParseChuck([]byte(validChuck)); err != nil || c.Warden != nil {
		t.Errorf("without a warden: %v %v", c, err)
	}
	// Every problem at once.
	_, err = ParseChuck([]byte(validChuck + "warden:\n  model: claude-x\n  effort: loads\n  monthly_usd: .nan\n  price: {input: -1}\n"))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"warden.model", "another", "warden.effort", "warden.monthly_usd", "warden.price.input", "warden.price: input and output"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
	for _, bad := range []string{"  model: ${X}", "  model: \"\"", "  key: sk-x"} {
		if _, err := ParseChuck([]byte(validChuck + strings.Replace(good, "  model: gpt-x", bad, 1))); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
