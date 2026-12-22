package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func withSetupApp(t *testing.T, section string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../config/chuck.yaml")
	if err != nil {
		t.Fatal(err)
	}
	head, rest, ok := strings.Cut(string(b), "\nsetup_app:\n")
	_, tail, ok2 := strings.Cut(rest, "\nworkers:\n")
	if !ok || !ok2 {
		t.Fatal("config/chuck.yaml has no setup_app section")
	}
	return []byte(head + "\n" + section + "workers:\n" + tail)
}

func TestSetupAppHoldsNoKey(t *testing.T) {
	var fields []string
	for _, f := range reflect.VisibleFields(reflect.TypeFor[SetupApp]()) {
		fields = append(fields, f.Name)
	}
	if want := []string{"ClientID", "ClientSecret"}; !reflect.DeepEqual(fields, want) {
		t.Fatalf("SetupApp has fields %v, want only %v: an app id or key would let chuck mint its tokens", fields, want)
	}
	for _, extra := range []string{"private_key: ${K}", "app_id: ${A}"} {
		_, err := ParseChuck(withSetupApp(t, "setup_app:\n  client_id: x\n  client_secret: ${S}\n  "+extra+"\n"))
		if err == nil {
			t.Errorf("%q was accepted", extra)
		}
	}
}

func TestSetupAppRules(t *testing.T) {
	for _, tc := range []struct {
		name, section string
		want          []string
	}{
		{"absent", "", nil},
		{"references", "setup_app:\n  client_id: ${I}\n  client_secret: ${S}\n", nil},
		{"literal client id", "setup_app:\n  client_id: Iv1.abc\n  client_secret: ${S}\n", nil},
		{"empty", "setup_app: {}\n", []string{"setup_app.client_id: required", "setup_app.client_secret: required"}},
		{"literal secret", "setup_app:\n  client_id: x\n  client_secret: hunter2\n", []string{"setup_app.client_secret: must be a ${VAR} reference"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseChuck(withSetupApp(t, tc.section))
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Error("error quotes the secret")
			}
		})
	}
}

func TestResolveSetupApp(t *testing.T) {
	c, err := LoadChuck("../../config")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CHUCK_SETUP_CLIENT_ID": "Iv1.id", "CHUCK_SETUP_CLIENT_SECRET": "shh"}
	got, err := c.ResolveSetupApp(func(k string) string { return env[k] })
	if err != nil || got != (SetupApp{ClientID: "Iv1.id", ClientSecret: "shh"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	_, err = c.ResolveSetupApp(func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "CHUCK_SETUP_CLIENT_ID") || !strings.Contains(err.Error(), "CHUCK_SETUP_CLIENT_SECRET") {
		t.Fatalf("want both unset variables, got %v", err)
	}
	if _, err := (&Chuck{}).ResolveSetupApp(func(string) string { return "x" }); err == nil {
		t.Fatal("no setup_app section resolved")
	}
}

// The loop is on only when Resolve succeeds, so an uncreated setup App must
// not make it fail.
func TestResolveIgnoresSetupApp(t *testing.T) {
	c, err := LoadChuck("../../config")
	if err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	var asked []string
	r, err := c.Resolve(func(k string) string {
		asked = append(asked, k)
		if strings.HasSuffix(k, "PRIVATE_KEY") {
			return key
		}
		return "1"
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.SetupApp != nil {
		t.Errorf("Resolve's copy kept SetupApp: %+v", *r.SetupApp)
	}
	for _, k := range asked {
		if strings.HasPrefix(k, "CHUCK_SETUP_") {
			t.Errorf("Resolve read %s", k)
		}
	}
	if len(asked) == 0 {
		t.Fatal("Resolve read nothing")
	}
}
