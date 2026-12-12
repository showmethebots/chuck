package worker

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/engine"
	"github.com/showmethebots/chuck/internal/memory"
)

// upstream is a fake Anthropic API that records what reached it.
type upstream struct {
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []*http.Request
	bodies  []string
	handler http.HandlerFunc
}

func newUpstream(t *testing.T, fx *fixture, h http.HandlerFunc) *upstream {
	u := &upstream{handler: h}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs, u.bodies = append(u.reqs, r.Clone(r.Context())), append(u.bodies, string(b))
		u.mu.Unlock()
		u.handler(w, r)
	}))
	t.Cleanup(u.srv.Close)
	fx.m.AnthropicURL = u.srv.URL
	return u
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.reqs)
}

func jsonReply(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// started launches an intake run and fetches its spec, so the run is running.
func (fx *fixture) started(number int) (memory.Run, string) {
	fx.t.Helper()
	run, mc := fx.launch(fx.item(memory.KindIssue, number, "intake"), config.StageIntake)
	token := mc.Env[EnvToken]
	if code, _ := fx.getSpec(run, token); code != http.StatusOK {
		fx.t.Fatalf("spec: %d", code)
	}
	return fx.run(run.ID), token
}

// claudeCall posts to the proxy the way Claude Code does: the run token
// as x-api-key.
func (fx *fixture) claudeCall(runID int64, token, path, body string, hdr map[string]string) *http.Response {
	fx.t.Helper()
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/runs/%d/anthropic/%s", fx.srv.URL, runID, path), strings.NewReader(body))
	if err != nil {
		fx.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Api-Key", token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := fx.srv.Client().Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

const messageReply = `{"id":"msg_1","type":"message","model":"claude-sonnet-5-5-20261101","content":[],
	"usage":{"input_tokens":1000,"output_tokens":200,"cache_creation_input_tokens":3000,"cache_read_input_tokens":4000}}`

// A worker asking for a compressed response still gets its usage metered:
// the proxy drops the worker's Accept-Encoding, so upstream sees only the
// transport's own gzip, which the transport undoes before the meter.
func TestProxyMetersACompressedResponse(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch ae := r.Header.Get("Accept-Encoding"); {
		case strings.Contains(ae, "br"):
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, "\x1b\x00not json")
		case strings.Contains(ae, "gzip"):
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = io.WriteString(zw, messageReply)
			_ = zw.Close()
		default:
			_, _ = io.WriteString(w, messageReply)
		}
	})
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, map[string]string{"Accept-Encoding": "br, gzip"})
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "msg_1") {
		t.Fatalf("the worker got %d %q", resp.StatusCode, b)
	}
	if r := fx.usageOf(run.ID); r.InputTokens != 8000 || r.OutputTokens != 200 {
		t.Errorf("usage in %d out %d, want 8000 and 200", r.InputTokens, r.OutputTokens)
	}
}

func TestProxySwapsTheRunTokenForTheAPIKey(t *testing.T) {
	fx := newFixture(t)
	up := newUpstream(t, fx, jsonReply(http.StatusOK, messageReply))
	run, token := fx.started(12)
	if run.Credential != memory.CredentialAPIKey {
		t.Fatalf("credential %s", run.Credential)
	}
	resp := fx.claudeCall(run.ID, token, "v1/messages?beta=true", `{"model":"claude-sonnet-5-5","max_tokens":64}`,
		map[string]string{"Authorization": "Bearer " + token, "Cookie": "a=b", "Anthropic-Version": "2023-06-01"})
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "msg_1") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if up.count() != 1 {
		t.Fatalf("%d upstream requests", up.count())
	}
	got := up.reqs[0]
	if got.URL.Path != "/v1/messages" || got.URL.RawQuery != "beta=true" || up.bodies[0] != `{"model":"claude-sonnet-5-5","max_tokens":64}` {
		t.Errorf("forwarded %s ?%s %q", got.URL.Path, got.URL.RawQuery, up.bodies[0])
	}
	if got.Header.Get("X-Api-Key") != "sk-test-console-key" || got.Header.Get("Authorization") != "" || got.Header.Get("Cookie") != "" {
		t.Errorf("auth headers upstream: %v", got.Header)
	}
	if got.Header.Get("Anthropic-Version") != "2023-06-01" {
		t.Error("anthropic-version was not passed through")
	}
	for k, vs := range got.Header {
		for _, v := range vs {
			if strings.Contains(v, token) {
				t.Errorf("the run token reached upstream in %s", k)
			}
		}
	}

	r := fx.usageOf(run.ID)
	// testPrices: 1000*1 + 200*10 + 3000*2 + 4000*0.5 per million.
	if want := 0.011; r.CostUSD < want-1e-9 || r.CostUSD > want+1e-9 || r.InputTokens != 8000 || r.OutputTokens != 200 {
		t.Errorf("run usage $%v in %d out %d", r.CostUSD, r.InputTokens, r.OutputTokens)
	}
	rows, _ := fx.store.SpendForMonth(fx.ctx, fx.now)
	if len(rows) != 1 || rows[0].Credential != memory.CredentialAPIKey || rows[0].USD < 0.011-1e-9 || rows[0].USD > 0.011+1e-9 {
		t.Errorf("spend %+v", rows)
	}
}

func TestProxyOAuthRunSendsTheBearerToken(t *testing.T) {
	fx := newFixture(t)
	up := newUpstream(t, fx, jsonReply(http.StatusOK, messageReply))
	if err := fx.store.SetAPIKeyExhaustedUntil(fx.ctx, CreditsResetAt(fx.now), fx.now); err != nil {
		t.Fatal(err)
	}
	run, token := fx.started(12)
	if run.Credential != memory.CredentialOAuth {
		t.Fatalf("credential %s", run.Credential)
	}
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, map[string]string{"Anthropic-Beta": "some-beta"})
	_ = resp.Body.Close()
	got := up.reqs[0]
	if got.Header.Get("Authorization") != "Bearer oauth-test-token" || got.Header.Get("X-Api-Key") != "" {
		t.Errorf("auth headers upstream: %v", got.Header)
	}
	if b := got.Header.Get("Anthropic-Beta"); b != "some-beta,"+oauthBeta {
		t.Errorf("anthropic-beta %q", b)
	}
	fx.usageOf(run.ID)
	if rows, _ := fx.store.SpendForMonth(fx.ctx, fx.now); len(rows) != 1 || rows[0].Credential != memory.CredentialOAuth || rows[0].USD == 0 {
		t.Errorf("spend %+v", rows)
	}
}

func TestProxyStreams(t *testing.T) {
	fx := newFixture(t)
	release := make(chan struct{})
	newUpstream(t, fx, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1,\"cache_read_input_tokens\":1000}}}\n\n")
		w.(http.Flusher).Flush()
		<-release // the client must see the first event before the rest exists
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\""+strings.Repeat("y", 400)+"\"}}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":50}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64,"stream":true}`, nil)
	br := bufio.NewReader(resp.Body)
	first, err := br.ReadString('\n')
	if err != nil || first != "event: message_start\n" {
		t.Fatalf("first line %q, %v", first, err)
	}
	close(release)
	rest, _ := io.ReadAll(br)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), "message_stop") {
		t.Errorf("rest of stream: %q", rest)
	}
	r := fx.usageOf(run.ID)
	// opus at testPrices: 100*2 + 50*20 + 1000*1 per million.
	if want := 0.0022; r.CostUSD < want-1e-9 || r.CostUSD > want+1e-9 || r.InputTokens != 1100 || r.OutputTokens != 50 {
		t.Errorf("run usage $%v in %d out %d", r.CostUSD, r.InputTokens, r.OutputTokens)
	}
}

func TestProxyBillingErrorRelaunchesOnOAuth(t *testing.T) {
	nextDay := t0.Add(24 * time.Hour)
	firstOfMonth := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		reply http.HandlerFunc
		until time.Time
	}{
		"credit balance 400":  {jsonReply(http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`), nextDay},
		"billing_error":       {jsonReply(http.StatusPaymentRequired, `{"type":"error","error":{"type":"billing_error","message":"no"}}`), nextDay},
		"tier spend cap 429":  {jsonReply(http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"spend limit","details":{"error_code":"enforced_spend_limit_reached"}}}`), firstOfMonth},
		"own spend limit 400": {jsonReply(http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified API usage limits. You will regain access on 2027-01-01 at 00:00 UTC."}}`), firstOfMonth},
		"workspace limit 400": {jsonReply(http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified workspace API usage limits."}}`), firstOfMonth},
	} {
		reply := c.reply
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			newUpstream(t, fx, reply)
			run, token := fx.started(12)
			resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, nil)
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode < 400 || !strings.Contains(string(b), "error") {
				t.Errorf("the worker did not get the error: %d %s", resp.StatusCode, b)
			}
			r := fx.run(run.ID)
			if r.Status != memory.RunFailed || r.Reason != memory.ReasonCredits {
				t.Errorf("run %s %q, want failed credits", r.Status, r.Reason)
			}
			if len(fx.vs.got) != 1 || !fx.vs.got[0].SameAttempt || fx.vs.got[0].RunID != run.ID {
				t.Errorf("verdicts %+v", fx.vs.got)
			}
			until, _ := fx.store.APIKeyExhaustedUntil(fx.ctx)
			if !until.Equal(c.until) {
				t.Errorf("exhausted until %v, want %v", until, c.until)
			}
			if mc, _ := fx.fake.Get(r.MachineID); !mc.Destroyed {
				t.Error("the machine was left running")
			}
			// The tick's relaunch: OAuth, same attempt.
			it, _ := fx.store.ItemByID(fx.ctx, r.ItemID)
			next, _ := fx.launch(it, config.StageIntake)
			if next.Credential != memory.CredentialOAuth || next.Attempt != r.Attempt {
				t.Errorf("relaunch on %s attempt %d, want oauth attempt %d", next.Credential, next.Attempt, r.Attempt)
			}
		})
	}
}

func TestProxyOAuthFailureLeavesNoCredential(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, jsonReply(http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"invalid"}}`))
	_ = fx.store.SetAPIKeyExhaustedUntil(fx.ctx, CreditsResetAt(fx.now), fx.now)
	run, token := fx.started(12)
	_ = fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, nil).Body.Close()
	if len(fx.vs.got) != 1 || !fx.vs.got[0].Escalate || !strings.Contains(fx.vs.got[0].Err, "no working Claude credential") {
		t.Errorf("verdicts %+v", fx.vs.got)
	}
	if r := fx.run(run.ID); r.Status != memory.RunFailed {
		t.Errorf("run %s", r.Status)
	}
}

func TestProxyOtherErrorsPassThrough(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, jsonReply(http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || len(fx.vs.got) != 0 || fx.run(run.ID).Status != memory.RunRunning {
		t.Errorf("a rate limit ended the run: %d %+v", resp.StatusCode, fx.vs.got)
	}
}

func TestProxyRefusesWithoutForwarding(t *testing.T) {
	fx := newFixture(t)
	up := newUpstream(t, fx, jsonReply(http.StatusOK, messageReply))
	launching, mc := fx.launch(fx.item(memory.KindIssue, 11, "intake"), config.StageIntake)
	run, token := fx.started(12)
	other, otherToken := fx.started(13)

	cases := []struct {
		name  string
		id    int64
		token string
		path  string
		want  int
	}{
		{"no token", run.ID, "", "v1/messages", http.StatusUnauthorized},
		{"wrong token", run.ID, "not-the-token", "v1/messages", http.StatusUnauthorized},
		{"another run's token", run.ID, otherToken, "v1/messages", http.StatusUnauthorized},
		{"launching", launching.ID, mc.Env[EnvToken], "v1/messages", http.StatusUnauthorized},
		{"outside v1", run.ID, token, "api/oauth/profile", http.StatusNotFound},
		{"escaped dot-dot", run.ID, token, "v1/%2e%2e/api/oauth/profile", http.StatusNotFound},
		{"batches", run.ID, token, "v1/messages/batches", http.StatusNotFound},
		{"files", run.ID, token, "v1/files", http.StatusNotFound},
	}
	for _, c := range cases {
		resp := fx.claudeCall(c.id, c.token, c.path, `{"max_tokens":64}`, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.name, resp.StatusCode, c.want)
		}
	}
	// After the verdict closes the run.
	if code, _ := fx.postVerdict(other, otherToken, VerdictPost{Error: "gave up", ExitCode: new(int)}, nil); code != http.StatusOK {
		t.Fatalf("verdict %d", code)
	}
	resp := fx.claudeCall(other.ID, otherToken, "v1/messages", `{"max_tokens":64}`, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("after close: %d", resp.StatusCode)
	}
	if up.count() != 0 {
		t.Errorf("%d requests were forwarded", up.count())
	}
}

func TestLaunchCredentialChoice(t *testing.T) {
	t.Run("past the exhausted date goes back to the API key", func(t *testing.T) {
		fx := newFixture(t)
		_ = fx.store.SetAPIKeyExhaustedUntil(fx.ctx, CreditsResetAt(fx.now), fx.now)
		fx.now = CreditsResetAt(fx.now)
		run, _ := fx.launch(fx.item(memory.KindIssue, 12, "intake"), config.StageIntake)
		if run.Credential != memory.CredentialAPIKey {
			t.Errorf("credential %s on the reset date", run.Credential)
		}
	})
	t.Run("no API key uses OAuth", func(t *testing.T) {
		fx := newFixture(t)
		fx.m.Claude.APIKey = ""
		run, _ := fx.launch(fx.item(memory.KindIssue, 12, "intake"), config.StageIntake)
		if run.Credential != memory.CredentialOAuth {
			t.Errorf("credential %s", run.Credential)
		}
	})
	t.Run("neither escalates", func(t *testing.T) {
		fx := newFixture(t)
		fx.m.Claude.OAuthToken = ""
		_ = fx.store.SetAPIKeyExhaustedUntil(fx.ctx, CreditsResetAt(fx.now), fx.now)
		err := fx.m.Launch(fx.ctx, fx.req(fx.item(memory.KindIssue, 12, "intake"), config.StageIntake))
		var esc *engine.Escalation
		if !errors.As(err, &esc) || esc.Reason != "no working Claude credential" {
			t.Errorf("err %v", err)
		}
	})
	t.Run("an unpriced model escalates", func(t *testing.T) {
		fx := newFixture(t)
		fx.m.Spend.Prices = nil
		err := fx.m.Launch(fx.ctx, fx.req(fx.item(memory.KindIssue, 12, "intake"), config.StageIntake))
		var esc *engine.Escalation
		if !errors.As(err, &esc) || !strings.Contains(esc.Reason, "no price") {
			t.Errorf("err %v", err)
		}
	})
}

func TestCreditsResetAt(t *testing.T) {
	in := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	if got, want := CreditsResetAt(in), time.Date(2027, 1, 1, 23, 59, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("CreditsResetAt(%v) = %v, want %v", in, got, want)
	}
}

func TestSpendLimitResetAt(t *testing.T) {
	for in, want := range map[time.Time]time.Time{
		time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC):  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC): time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC):    time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got := SpendLimitResetAt(in); !got.Equal(want) {
			t.Errorf("SpendLimitResetAt(%v) = %v, want %v", in, got, want)
		}
	}
}

// Shapes close to an exhaustion error that are not one leave the
// credential alone: the worker sees the error and retries as it would.
func TestExhaustedUntilNearMisses(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"plain rate limit":        {429, `{"error":{"type":"rate_limit_error","message":"slow down"}}`},
		"other 429 error code":    {429, `{"error":{"type":"rate_limit_error","message":"x","details":{"error_code":"something_else"}}}`},
		"spend code on a 400":     {400, `{"error":{"type":"invalid_request_error","message":"x","details":{"error_code":"enforced_spend_limit_reached"}}}`},
		"echoed spend limit text": {400, `{"error":{"type":"invalid_request_error","message":"Bad header: You have reached your specified API usage limits"}}`},
		"spend text on a 429":     {429, `{"error":{"type":"rate_limit_error","message":"You have reached your specified API usage limits"}}`},
		"overloaded":              {529, `{"error":{"type":"overloaded_error","message":"busy"}}`},
	} {
		var e apiError
		if err := json.Unmarshal([]byte(c.body), &e); err != nil {
			t.Fatal(err)
		}
		if until, ok := exhaustedUntil(c.status, e, t0); ok {
			t.Errorf("%s: exhausted until %v", name, until)
		}
	}
}

// usageOf waits for the proxy to record a run's usage: it does so when the
// upstream body ends, which can be just after the client has read it all.
func (fx *fixture) usageOf(id int64) memory.Run {
	fx.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r := fx.run(id)
		if r.CostUSD > 0 || time.Now().After(deadline) {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProxyIgnoresAnEchoedCreditMessage(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, jsonReply(http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected value(s) `+"`credit balance is too low`"+` for the anthropic-beta header"}}`))
	run, token := fx.started(12)
	_ = fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, nil).Body.Close()
	if until, _ := fx.store.APIKeyExhaustedUntil(fx.ctx); !until.IsZero() || len(fx.vs.got) != 0 {
		t.Errorf("an echoed message marked the key exhausted: %v %+v", until, fx.vs.got)
	}
}

func TestProxyPricesAnUnlistedModelAtTheDearest(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, jsonReply(http.StatusOK, `{"model":"claude-unlisted","usage":{"input_tokens":1000000}}`))
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64}`, nil)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// The dearest input in testPrices is opus's $2, not the run's sonnet $1.
	if r := fx.usageOf(run.ID); r.CostUSD != 2 {
		t.Errorf("cost $%v, want $2", r.CostUSD)
	}
}

// A stream cut off before its message_delta is still metered for what was
// generated, estimated high, so hanging up early cannot dodge the caps.
func TestProxyMetersACutOffStream(t *testing.T) {
	fx := newFixture(t)
	text := strings.Repeat("x", 400)
	newUpstream(t, fx, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\""+text+"\"}}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // the connection drops mid-stream
	})
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":64,"stream":true}`, nil)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	r := fx.usageOf(run.ID)
	if r.OutputTokens < int64(len(text))/streamDeltaBytesPerToken || r.InputTokens != 100 {
		t.Errorf("usage in %d out %d, want 100 in and at least %d out", r.InputTokens, r.OutputTokens, len(text)/streamDeltaBytesPerToken)
	}
}

// Omitted thinking streams an empty thinking_delta and a signature, yet is
// billed as output: a stream cut off before its message_delta is charged
// the request's max_tokens.
func TestProxyMetersACutOffOmittedThinkingStream(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"c2ln\"}}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":32000,"stream":true}`, nil)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if r := fx.usageOf(run.ID); r.OutputTokens != 32000 || r.InputTokens != 100 {
		t.Errorf("usage in %d out %d, want 100 in and 32000 out", r.InputTokens, r.OutputTokens)
	}
}

// A non-streamed response cut off before its usage is charged max_tokens.
func TestProxyMetersACutOffJSONResponse(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","content":[`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	run, token := fx.started(12)
	resp := fx.claudeCall(run.ID, token, "v1/messages", `{"max_tokens":4096}`, nil)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if r := fx.usageOf(run.ID); r.OutputTokens != 4096 || r.CostUSD == 0 {
		t.Errorf("usage $%v out %d, want 4096 out at a price", r.CostUSD, r.OutputTokens)
	}
}

// A messages call without a readable, positive max_tokens is refused
// before anything goes upstream; count_tokens needs none.
func TestProxyNeedsMaxTokens(t *testing.T) {
	fx := newFixture(t)
	up := newUpstream(t, fx, jsonReply(http.StatusOK, `{"input_tokens":5}`))
	run, token := fx.started(12)
	for _, body := range []string{`{}`, `{"max_tokens":0}`, `{"max_tokens":"64"}`, `not json`} {
		resp := fx.claudeCall(run.ID, token, "v1/messages", body, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, resp.StatusCode)
		}
	}
	if up.count() != 0 {
		t.Fatalf("%d requests were forwarded", up.count())
	}
	resp := fx.claudeCall(run.ID, token, "v1/messages/count_tokens", `{"messages":[]}`, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || up.count() != 1 || up.bodies[0] != `{"messages":[]}` {
		t.Errorf("count_tokens: %d, %d forwarded", resp.StatusCode, up.count())
	}
}

// The read deadline covers reading the body only: a stream that outlasts
// it still reaches the worker whole and is metered exactly.
func TestProxyLongStreamOutlastsTheReadDeadline(t *testing.T) {
	old := proxyReadTime
	proxyReadTime = 200 * time.Millisecond
	t.Cleanup(func() { proxyReadTime = old })
	fx := newFixture(t)
	newUpstream(t, fx, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(4 * proxyReadTime)
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n")
	})
	// With and without a Content-Length: a body of unknown length is read
	// to EOF, which starts net/http's background read on the connection.
	for i, sized := range []bool{true, false} {
		run, token := fx.started(12 + i)
		var body io.Reader = strings.NewReader(`{"max_tokens":32000,"stream":true}`)
		if !sized {
			body = io.MultiReader(body)
		}
		req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/runs/%d/anthropic/v1/messages", fx.srv.URL, run.ID), body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", token)
		resp, err := fx.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || !strings.Contains(string(b), "message_delta") {
			t.Fatalf("sized %v: stream cut off: %v, %q", sized, err, b)
		}
		if r := fx.usageOf(run.ID); r.OutputTokens != 7 || r.InputTokens != 100 {
			t.Errorf("sized %v: usage in %d out %d, want 100 and 7", sized, r.InputTokens, r.OutputTokens)
		}
	}
}

// A messages call written upstream that fails before any response is
// charged its max_tokens and an input estimate; a call refused before it
// went upstream is not charged.
func TestProxyMetersACallThatGotNoResponse(t *testing.T) {
	fx := newFixture(t)
	newUpstream(t, fx, func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler) // the connection resets before headers
	})
	run, token := fx.started(12)
	body := `{"max_tokens":4096,"pad":"` + strings.Repeat("x", 4000) + `"}`
	resp := fx.claudeCall(run.ID, token, "v1/messages", body, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
	r := fx.usageOf(run.ID)
	if r.OutputTokens != 4096 || r.InputTokens != int64(len(body))/inputBytesPerToken || r.CostUSD == 0 {
		t.Errorf("usage $%v in %d out %d, want %d in and 4096 out at a price", r.CostUSD, r.InputTokens, r.OutputTokens, len(body)/inputBytesPerToken)
	}

	// Unreachable upstream: nothing was written, nothing is charged.
	fx2 := newFixture(t)
	up := newUpstream(t, fx2, jsonReply(http.StatusOK, messageReply))
	up.srv.Close()
	run2, token2 := fx2.started(12)
	resp = fx2.claudeCall(run2.ID, token2, "v1/messages", `{"max_tokens":4096}`, nil)
	_ = resp.Body.Close()
	if r := fx2.usageOf(run2.ID); resp.StatusCode != http.StatusBadGateway || r.OutputTokens != 0 || r.CostUSD != 0 {
		t.Errorf("unreachable: %d, usage $%v out %d, want 502 and nothing", resp.StatusCode, r.CostUSD, r.OutputTokens)
	}
}

// A worker that cancels while upstream is still working (a long prefill)
// is charged too.
func TestProxyMetersAWorkerThatHangsUpBeforeAResponse(t *testing.T) {
	fx := newFixture(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	newUpstream(t, fx, func(http.ResponseWriter, *http.Request) {
		close(arrived)
		<-release
	})
	// After newUpstream, so it runs before the server's Close.
	t.Cleanup(func() { close(release) })
	run, token := fx.started(12)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/runs/%d/anthropic/v1/messages", fx.srv.URL, run.ID), strings.NewReader(`{"max_tokens":2048}`))
	req.Header.Set("X-Api-Key", token)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := fx.srv.Client().Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-arrived
	cancel()
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for fx.usageOf(run.ID).OutputTokens == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if r := fx.usageOf(run.ID); r.OutputTokens != 2048 {
		t.Errorf("usage out %d, want 2048", r.OutputTokens)
	}
}

// Request bodies held at once are bounded per run and overall; a request
// past the budget gets 429 without going upstream.
func TestProxyBoundsTheBodiesItHolds(t *testing.T) {
	fx := newFixture(t)
	fx.m.ProxyMemory = 2000 // 1000 per run
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	up := newUpstream(t, fx, func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		jsonReply(http.StatusOK, messageReply)(w, r)
	})
	run, token := fx.started(12)
	other, otherToken := fx.started(13)
	body := `{"max_tokens":64,"pad":"` + strings.Repeat("x", 700) + `"}`

	results := make(chan int, 2)
	call := func(id int64, tok string) {
		resp := fx.claudeCall(id, tok, "v1/messages", body, nil)
		_ = resp.Body.Close()
		results <- resp.StatusCode
	}
	go call(run.ID, token)
	<-arrived
	// The same run is at its half of the budget.
	if resp := fx.claudeCall(run.ID, token, "v1/messages", body, nil); resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Errorf("same run: %d, want 429 with Retry-After", resp.StatusCode)
	}
	// Another run still fits.
	go call(other.ID, otherToken)
	<-arrived
	// Overall the budget is now full.
	third, thirdToken := fx.started(14)
	if resp := fx.claudeCall(third.ID, thirdToken, "v1/messages", body, nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("third run: %d, want 429", resp.StatusCode)
	}
	if up.count() != 2 {
		t.Errorf("%d forwarded, want 2", up.count())
	}
	close(release)
	for range 2 {
		if c := <-results; c != http.StatusOK {
			t.Errorf("held call: %d, want 200", c)
		}
	}
	// Released: the run fits again. The worker can read a response before
	// its handler returns the budget, so allow a moment.
	code, deadline := 0, time.Now().Add(5*time.Second)
	for code != http.StatusOK && time.Now().Before(deadline) {
		resp := fx.claudeCall(run.ID, token, "v1/messages", body, nil)
		_ = resp.Body.Close()
		if code = resp.StatusCode; code == http.StatusTooManyRequests {
			time.Sleep(10 * time.Millisecond)
		} else if code != http.StatusOK {
			break
		}
	}
	if code != http.StatusOK {
		t.Errorf("after release: %d, want 200", code)
	}
}
