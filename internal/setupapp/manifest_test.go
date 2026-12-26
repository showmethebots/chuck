package setupapp

import (
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The manifest asks for exactly the permissions #114 lists, plus the reads
// doctor makes from the Repos page (#140), and the page that posts it
// carries the same manifest.
func TestManifest(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Public             bool              `json:"public"`
		CallbackURLs       []string          `json:"callback_urls"`
		DefaultPermissions map[string]string `json:"default_permissions"`
		DefaultEvents      []string          `json:"default_events"`
		HookAttributes     any               `json:"hook_attributes"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"actions":                        "read",
		"administration":                 "write",
		"contents":                       "write",
		"environments":                   "read",
		"issues":                         "write",
		"metadata":                       "read",
		"pull_requests":                  "write",
		"repository_custom_properties":   "write",
		"secrets":                        "read",
		"workflows":                      "write",
		"organization_administration":    "write",
		"organization_custom_properties": "admin",
	}
	if !maps.Equal(m.DefaultPermissions, want) {
		t.Errorf("permissions %v, want %v", m.DefaultPermissions, want)
	}
	if m.Public || len(m.DefaultEvents) != 0 || m.HookAttributes != nil {
		t.Errorf("want a private App with no events and no webhook, got public %v, events %v, hook %v",
			m.Public, m.DefaultEvents, m.HookAttributes)
	}
	// A dashboard sign-in comes back to the deployed chuck's callback.
	fly, err := os.ReadFile("../../deploy/fly.toml")
	if err != nil {
		t.Fatal(err)
	}
	public := regexp.MustCompile(`CHUCK_PUBLIC_URL = "([^"]+)"`).FindSubmatch(fly)
	if public == nil {
		t.Fatal("deploy/fly.toml names no CHUCK_PUBLIC_URL")
	}
	if want := []string{string(public[1]) + "/oauth/callback"}; !slices.Equal(m.CallbackURLs, want) {
		t.Errorf("callback_urls %q, want %q", m.CallbackURLs, want)
	}
	page, err := os.ReadFile("create-app.html")
	if err != nil {
		t.Fatal(err)
	}
	// Inside a textarea only "&" and "<" are read as markup.
	if strings.ContainsAny(string(raw), "&<") {
		t.Error("manifest.json holds a character the page would have to escape")
	}
	if !strings.Contains(string(page), ">\n"+string(raw)+"</textarea>") {
		t.Error("create-app.html does not carry manifest.json as it is")
	}
}

// A SIGTERM waits for an exchange and a revoke at most, and Litestream still
// needs time to flush before Fly kills the Machine.
func TestSignInFitsKillTimeout(t *testing.T) {
	fly, err := os.ReadFile("../../deploy/fly.toml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`kill_timeout = "([^"]+)"`).FindSubmatch(fly)
	if m == nil {
		t.Fatal("deploy/fly.toml names no kill_timeout")
	}
	kill, err := time.ParseDuration(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if worst := exchangeTimeout + revokeTimeout; worst > kill-10*time.Second {
		t.Errorf("a sign-in can hold shutdown %v of kill_timeout %v", worst, kill)
	}
}
