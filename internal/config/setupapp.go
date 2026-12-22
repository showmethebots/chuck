package config

import (
	"errors"
)

// SetupApp is the chuck-setup GitHub App (#114), which sets repos up as the
// person who asks. chuck holds no app id and no private key for it: only
// what a person's sign-in and the revoke after an apply need. Adding either
// field would let chuck act as the App with nobody there.
type SetupApp struct {
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
}

func (s *SetupApp) validate(p *problems) {
	checkValue(p, "setup_app.client_id", s.ClientID, false)
	// A secret written into the file would be committed and baked into the
	// image, so it may only name an environment variable.
	checkValue(p, "setup_app.client_secret", s.ClientSecret, true)
}

// ResolveSetupApp resolves setup_app's ${VAR} references. It is apart from
// Resolve on purpose: the loop is on only when Resolve succeeds, and a
// setup App that is not created yet must not turn the loop off.
func (c *Chuck) ResolveSetupApp(getenv func(string) string) (SetupApp, error) {
	if c.SetupApp == nil {
		return SetupApp{}, errors.New("setup_app: not in chuck.yaml")
	}
	var p problems
	sub := func(at, v string) string {
		return refRe.ReplaceAllStringFunc(v, func(ref string) string {
			name := refRe.FindStringSubmatch(ref)[1]
			val := getenv(name)
			if val == "" {
				p.add("%s: environment variable %s is not set", at, name)
			}
			return val
		})
	}
	s := SetupApp{
		ClientID:     sub("setup_app.client_id", c.SetupApp.ClientID),
		ClientSecret: sub("setup_app.client_secret", c.SetupApp.ClientSecret),
	}
	if err := p.err(); err != nil {
		return SetupApp{}, err
	}
	return s, nil
}
