package setupapp

// The dashboard's sign-in: GitHub's web flow with PKCE, from a press to the
// callback. The device flow (ApplyDevice) is the CLI's.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// ErrWrongPerson is a sign-in GitHub finished as someone other than the
// person who pressed. Nothing was applied.
var ErrWrongPerson = errors.New("GitHub signed in a different person from the one who pressed")

// AuthorizeURL is where a browser goes to sign in for one apply. challenge is
// the S256 PKCE challenge of the verifier ApplyWeb is later given, and login
// is who is expected to sign in. GitHub sends the browser back to the App's
// callback URL, which its settings hold.
func (a *App) AuthorizeURL(state, challenge, login string) (string, error) {
	if err := a.configured(); err != nil {
		return "", err
	}
	q := url.Values{
		"client_id":             {a.ClientID},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"allow_signup":          {"false"},
		"login":                 {login},
	}
	return base(a.GitHubURL, "https://github.com") + "/login/oauth/authorize?" + q.Encode(), nil
}

// ApplyWeb finishes a web sign-in and runs one apply: it trades code for the
// person's token and runs fn only if GitHub says they are userID. The token
// is revoked as Apply revokes it, and never leaves this package.
func (a *App) ApplyWeb(ctx context.Context, code, verifier string, userID int64, fn func(context.Context, *Client) error) error {
	// Before the exchange: a token that cannot be revoked must not be made.
	if err := a.configured(); err != nil {
		return err
	}
	// The exchange is not cancelled with ctx: a token GitHub made and chuck
	// never read could not be revoked. A cancelled ctx then fails the first
	// call, and the token is revoked.
	xctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exchangeTimeout)
	defer cancel()
	token, err := a.webToken(xctx, code, verifier)
	if err != nil {
		return fmt.Errorf("sign-in: %w", err)
	}
	return a.Apply(ctx, token, func(ctx context.Context, c *Client) error {
		var u struct {
			ID int64 `json:"id"`
		}
		if err := c.Do(ctx, http.MethodGet, "/user", nil, &u); err != nil {
			return fmt.Errorf("sign-in: %w", err)
		}
		if u.ID <= 0 || u.ID != userID {
			return ErrWrongPerson
		}
		return fn(ctx, c)
	})
}

func (a *App) webToken(ctx context.Context, code, verifier string) (string, error) {
	if code == "" || verifier == "" {
		return "", errors.New("no code to exchange")
	}
	// The refresh token GitHub may also send is deliberately not read.
	var t struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	err := a.oauth(ctx, "/login/oauth/access_token", url.Values{
		"client_id":     {a.ClientID},
		"client_secret": {a.ClientSecret},
		"code":          {code},
		"code_verifier": {verifier},
	}, &t)
	switch {
	case err != nil:
		return "", err
	case t.Error != "":
		return "", fmt.Errorf("token response: %q", clip(t.Error))
	case t.AccessToken == "":
		return "", errors.New("token response: no token")
	}
	return t.AccessToken, nil
}
