// Package setupapp is chuck's client for the chuck-setup GitHub App (#114),
// which sets repos up as the person who asks.
//
// It acts only as that person. Every call carries their user access token,
// so GitHub allows only what both they and the App may do. The token is held
// in memory for one apply and revoked when the apply ends, however it ends.
// chuck holds no private key for this App and this package has no way to
// sign with one, so nothing here can mint an installation token.
package setupapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// revokeTimeout bounds the revoke, which runs even when the apply was
	// cancelled. With exchangeTimeout it is the longest a stopping chuck
	// waits here, and must leave room in deploy/fly.toml's kill_timeout.
	revokeTimeout = 10 * time.Second
	// exchangeTimeout bounds a web sign-in's code exchange, which also runs
	// when cancelled.
	exchangeTimeout = 8 * time.Second
	// maxBody caps a response read into memory.
	maxBody = 4 << 20
	// deviceGrant is the device flow's grant_type (RFC 8628).
	deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	// slowDown is added to the poll interval when GitHub asks and names no
	// interval of its own.
	slowDown = 5 * time.Second
	// maxDeviceWait bounds a sign-in whatever GitHub says its code lasts.
	maxDeviceWait = 15 * time.Minute
)

// ErrNotRevoked is wrapped by the error of an apply whose token GitHub did
// not confirm revoked. The person should revoke chuck-setup's authorization
// by hand, at https://github.com/settings/apps/authorizations.
var ErrNotRevoked = errors.New("the sign-in token was not revoked; revoke it at https://github.com/settings/apps/authorizations")

// App signs people in to chuck-setup and runs applies as them.
type App struct {
	// ClientID and ClientSecret are config.SetupApp's, resolved. The secret
	// is needed to revoke, so no sign-in starts without it.
	ClientID     string
	ClientSecret string

	// GitHubURL and APIURL default to https://github.com and
	// https://api.github.com; tests point them at a fake.
	GitHubURL string
	APIURL    string
	// HTTP defaults to a client with a 30 s timeout. Redirects are refused
	// whatever it says: a redirected write would turn into a read.
	HTTP *http.Client
	// Sleep waits between device flow polls; tests replace it.
	Sleep func(context.Context, time.Duration) error
}

// Client calls GitHub's API as the signed-in person. It is good only inside
// the apply it was made for, and never hands the token out.
type Client struct {
	app   *App
	token string
}

// APIError is GitHub refusing a call.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: status %d: %s", e.Method, e.Path, e.Status, e.Message)
}

// HTTPStatus is the status GitHub answered with.
func (e *APIError) HTTPStatus() int { return e.Status }

// Apply runs fn as the person token belongs to, then revokes token, whether
// fn returns, fails or panics. It takes ownership of the token: the caller
// must not keep or reuse it. ApplyWeb (the dashboard) and ApplyDevice (the
// CLI) call it with the token their sign-in got.
func (a *App) Apply(ctx context.Context, token string, fn func(context.Context, *Client) error) (err error) {
	if token == "" {
		return errors.New("no user token")
	}
	c := &Client{app: a, token: token}
	defer func() {
		p := recover()
		c.token = ""
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
		defer cancel()
		if rerr := a.revoke(rctx, token); rerr != nil {
			err = errors.Join(err, fmt.Errorf("%w (%w)", ErrNotRevoked, rerr))
			if p != nil {
				// A panic returns nothing, so say it in the panic.
				p = fmt.Errorf("panic: %v; %w", p, err)
			}
		}
		if p != nil {
			panic(p)
		}
	}()
	if err := a.configured(); err != nil {
		return err
	}
	return fn(ctx, c)
}

func (a *App) configured() error {
	if a.ClientID == "" || a.ClientSecret == "" {
		return errors.New("chuck-setup is not configured: its client id and client secret are both needed")
	}
	return nil
}

// DeviceCode is what the person is shown to sign in from a terminal.
type DeviceCode struct {
	UserCode        string
	VerificationURI string
}

// ApplyDevice signs the person in with GitHub's device flow, calling show
// with the code to enter, and then runs Apply with their token.
func (a *App) ApplyDevice(ctx context.Context, show func(DeviceCode), fn func(context.Context, *Client) error) error {
	// Before anyone signs in: a token that cannot be revoked must not be
	// made.
	if err := a.configured(); err != nil {
		return err
	}
	token, err := a.deviceToken(ctx, show)
	if err != nil {
		return fmt.Errorf("sign-in: %w", err)
	}
	return a.Apply(ctx, token, fn)
}

func (a *App) deviceToken(ctx context.Context, show func(DeviceCode)) (string, error) {
	var code struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
	}
	if err := a.oauth(ctx, "/login/device/code", url.Values{"client_id": {a.ClientID}}, &code); err != nil {
		return "", err
	}
	if code.Error != "" {
		return "", fmt.Errorf("device code: %s", clip(code.Error))
	}
	if code.DeviceCode == "" || code.UserCode == "" || code.VerificationURI == "" {
		return "", errors.New("device code: incomplete response")
	}
	show(DeviceCode{UserCode: code.UserCode, VerificationURI: code.VerificationURI})

	interval := max(time.Duration(code.Interval)*time.Second, slowDown)
	wait := min(time.Duration(code.ExpiresIn)*time.Second, maxDeviceWait)
	// Time is counted in the sleeps asked for, so a test needs no clock.
	for waited := interval; waited <= wait; waited += interval {
		if err := a.sleep(ctx, interval); err != nil {
			return "", err
		}
		// The refresh token GitHub may also send is deliberately not read.
		var t struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			Interval    int    `json:"interval"`
		}
		err := a.oauth(ctx, "/login/oauth/access_token", url.Values{
			"client_id":   {a.ClientID},
			"device_code": {code.DeviceCode},
			"grant_type":  {deviceGrant},
		}, &t)
		switch {
		case err != nil:
			return "", err
		case t.AccessToken != "":
			return t.AccessToken, nil
		case t.Error == "authorization_pending":
		case t.Error == "slow_down":
			interval = max(time.Duration(t.Interval)*time.Second, interval+slowDown)
		default:
			return "", fmt.Errorf("token response: %q", clip(t.Error))
		}
	}
	return "", errors.New("the sign-in code expired before it was entered")
}

func (a *App) sleep(ctx context.Context, d time.Duration) error {
	if a.Sleep != nil {
		return a.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// oauth posts a form to github.com and decodes the JSON answer into out.
func (a *App) oauth(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base(a.GitHubURL, "https://github.com")+path,
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST %s: status %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}
	return nil
}

// revoke deletes token. It authenticates as the App's OAuth client, as
// webToken does to trade a sign-in code.
func (a *App) revoke(ctx context.Context, token string) error {
	if err := a.configured(); err != nil {
		return err
	}
	path := "/applications/" + url.PathEscape(a.ClientID) + "/token"
	req, err := a.request(ctx, http.MethodDelete, path, map[string]string{"access_token": token})
	if err != nil {
		return err
	}
	req.SetBasicAuth(a.ClientID, a.ClientSecret)
	return a.send(req, path, http.StatusNoContent, nil)
}

// Do calls the API as the person: method on path (which starts with "/"),
// sending in as JSON unless nil and decoding the answer into out unless nil.
// A status outside 2xx is an *APIError.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	if c.token == "" {
		return errors.New("the apply this client was made for has ended")
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("path %q does not start with \"/\"", path)
	}
	req, err := c.app.request(ctx, method, path, in)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.app.send(req, path, 0, out)
}

func (a *App) request(ctx context.Context, method, path string, in any) (*http.Request, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base(a.APIURL, "https://api.github.com")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// send does req. want is the one status that succeeds, or 0 for any 2xx.
func (a *App) send(req *http.Request, path string, want int, out any) error {
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	ok := resp.StatusCode == want || want == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300
	if !ok {
		return &APIError{Method: req.Method, Path: path, Status: resp.StatusCode, Message: clip(reason(resp.Body))}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
		return fmt.Errorf("%s %s: %w", req.Method, path, err)
	}
	return nil
}

// reason is why GitHub refused a call. For some, such as a repo name that is
// taken, only the list of errors beside the message says it.
func reason(body io.Reader) string {
	var e struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	_ = json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&e)
	out := e.Message
	for _, raw := range e.Errors {
		var one struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &one) != nil {
			_ = json.Unmarshal(raw, &one.Message)
		}
		if one.Message != "" {
			out += " (" + one.Message + ")"
		}
	}
	return out
}

func (a *App) client() *http.Client {
	c := http.Client{Timeout: 30 * time.Second}
	if a.HTTP != nil {
		c = *a.HTTP
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func base(set, def string) string {
	if set != "" {
		return strings.TrimSuffix(set, "/")
	}
	return def
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
