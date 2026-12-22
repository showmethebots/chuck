package setupapp

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"
)

// The manifest asks for exactly the permissions #114 lists, and the page
// that posts it carries the same manifest.
func TestManifest(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Public             bool              `json:"public"`
		DefaultPermissions map[string]string `json:"default_permissions"`
		DefaultEvents      []string          `json:"default_events"`
		HookAttributes     any               `json:"hook_attributes"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"administration":                 "write",
		"contents":                       "write",
		"issues":                         "write",
		"metadata":                       "read",
		"pull_requests":                  "write",
		"repository_custom_properties":   "write",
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
