package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/engine"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// Claude holds chuck's Claude credentials. They never leave chuck: a
// worker reaches Claude through the proxy with its run token.
type Claude struct {
	APIKey     string // ANTHROPIC_API_KEY, the Console key, used first
	OAuthToken string // CLAUDE_CODE_OAUTH_TOKEN, the fallback
}

// DefaultAnthropicURL is where the proxy forwards when Manager.AnthropicURL
// is empty.
const DefaultAnthropicURL = "https://api.anthropic.com"

// oauthBeta is the anthropic-beta flag the Messages API wants alongside an
// OAuth bearer token. Claude Code sends it itself only when it holds the
// OAuth token, and a worker holds the run token as an API key.
const oauthBeta = "oauth-2025-04-20"

// proxyReadTime replaces the server's 30 s read timeout while a proxied
// request's body is read: a long conversation is a large body. Once the
// body is in, the deadline is cleared, so a long stream is not cut off. A
// variable so a test can shorten it.
var proxyReadTime = 10 * time.Minute

// Proxy limits.
const (
	// maxUsageBody bounds how much of a non-streamed response is kept to
	// read its usage, and maxErrorBody of an error response.
	maxUsageBody = 4 << 20
	maxErrorBody = 64 << 10
	// maxSSELine bounds one server-sent event line kept for parsing.
	maxSSELine = 1 << 20
	// streamDeltaBytesPerToken is the rate an unfinished stream's output
	// is estimated at. A token is usually 3 to 4 bytes of text, so 2
	// overcounts on purpose.
	streamDeltaBytesPerToken = 2
	// maxRequestBody bounds a proxied request body, which is read whole to
	// find its max_tokens. It matches the Messages API's own request limit.
	maxRequestBody = 32 << 20
	// defaultProxyMemory bounds the request bodies the proxy holds at
	// once, across all runs; one run may hold half of it, enough for one
	// body of maxRequestBody. A body is held until its response ends.
	// Beside the webhook's 2×25 MB, it keeps the proxy well inside the
	// Machine's 512 MB.
	defaultProxyMemory = 2 * maxRequestBody
	// inputBytesPerToken estimates the input of a messages call that got
	// no response: about one token per 4 bytes of request JSON.
	inputBytesPerToken = 4
)

// proxyBudget counts the request body bytes the proxy holds, overall and
// per run.
type proxyBudget struct {
	mu    sync.Mutex
	total int64
	runs  map[int64]int64
}

// take reserves n bytes for run, or reports false when that would pass
// limit overall, or limit/2 for the run.
func (b *proxyBudget) take(run, n, limit int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.total+n > limit || b.runs[run]+n > limit/2 {
		return false
	}
	if b.runs == nil {
		b.runs = map[int64]int64{}
	}
	b.total += n
	b.runs[run] += n
	return true
}

// give returns n bytes run took.
func (b *proxyBudget) give(run, n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total -= n
	if b.runs[run] -= n; b.runs[run] <= 0 {
		delete(b.runs, run)
	}
}

// creditRetry is how long an API key out of credit balance waits before it
// is tried again. Purchased credits come back only with a purchase, and a
// plan's monthly API credits on its own billing day, so chuck does not
// guess the day: a retry that finds the balance still empty marks the key
// again and relaunches on the OAuth token as the same attempt, and a
// top-up is noticed within a day.
const creditRetry = 24 * time.Hour

// CreditsResetAt is when an API key that ran out of credit balance at now
// is next tried: creditRetry later.
func CreditsResetAt(now time.Time) time.Time {
	return now.Add(creditRetry)
}

// SpendLimitResetAt is when an API key that reached a spend limit at now
// is next tried: 00:00 UTC on the 1st of the next month, when the tier's
// monthly spend cap resets. A limit the organization set itself may name
// another date in its message; the 1st is the default, and a retry that
// still finds the limit marks the key again.
func SpendLimitResetAt(now time.Time) time.Time {
	y, mo, _ := now.UTC().Date()
	return time.Date(y, mo+1, 1, 0, 0, 0, 0, time.UTC)
}

// errNoCredential escalates a launch when neither Claude credential is
// usable.
var errNoCredential = &engine.Escalation{Reason: "no working Claude credential"}

// credential picks a launch's credential: the API key unless it is marked
// exhausted until after now (a past date reads as usable: nothing clears
// the setting) or unset, then the OAuth token.
func (m *Manager) credential(ctx context.Context, now time.Time) (string, error) {
	until, err := m.Store.APIKeyExhaustedUntil(ctx)
	if err != nil {
		return "", err
	}
	switch {
	case m.Claude.APIKey != "" && !until.After(now):
		return memory.CredentialAPIKey, nil
	case m.Claude.OAuthToken != "":
		return memory.CredentialOAuth, nil
	}
	return "", errNoCredential
}

// proxyAuth finds the run a proxied request belongs to. Claude Code sends
// ANTHROPIC_API_KEY, the run token, as x-api-key.
func (m *Manager) proxyAuth(r *http.Request) (memory.Run, bool) {
	if k := r.Header.Get("X-Api-Key"); k != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+k)
	}
	return m.auth(r)
}

// serveAnthropic is the Claude proxy: /api/runs/{id}/anthropic/v1/... to
// the Anthropic API, with the run token swapped for the run's credential,
// the response streamed back and its usage recorded.
func (m *Manager) serveAnthropic(w http.ResponseWriter, r *http.Request) {
	run, ok := m.proxyAuth(r)
	if !ok || run.Status != memory.RunRunning {
		refuse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// The path value is decoded, so an escaped "%2e%2e" arrives as "..":
	// clean it before checking it stays under v1/.
	rest := strings.TrimPrefix(path.Clean("/"+r.PathValue("rest")), "/")
	// Only what is metered: a batch or file call is billed later, outside
	// any response the proxy can read.
	if r.Method != http.MethodPost || (rest != "v1/messages" && rest != "v1/messages/count_tokens") {
		refuse(w, http.StatusNotFound, "only POST /v1/messages and /v1/messages/count_tokens are proxied")
		return
	}
	secret := m.Claude.APIKey
	if run.Credential == memory.CredentialOAuth {
		secret = m.Claude.OAuthToken
	}
	if secret == "" {
		refuse(w, http.StatusBadGateway, "chuck holds no "+run.Credential+" credential")
		return
	}
	base := m.AnthropicURL
	if base == "" {
		base = DefaultAnthropicURL
	}
	target, err := url.Parse(base)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "bad upstream")
		return
	}
	// Hold a body only within the memory budget. A body of unknown length
	// reserves the most a body may be.
	size := r.ContentLength
	if size < 0 {
		size = maxRequestBody
	}
	if size > maxRequestBody {
		refuse(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	limit := m.ProxyMemory
	if limit <= 0 {
		limit = defaultProxyMemory
	}
	if !m.proxyMem.take(run.ID, size, limit) {
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusTooManyRequests, "too many proxied requests in flight")
		return
	}
	defer m.proxyMem.give(run.ID, size)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(proxyReadTime))
	// A response that ends with no final usage is charged its max_tokens
	// as output, the ceiling on what it can bill (thinking included), so
	// a messages call must name one chuck can read.
	maxTokens, status, msg := readMaxTokens(r, rest == "v1/messages")
	if status != 0 {
		refuse(w, status, msg)
		return
	}
	// The body is in. net/http's background read of the connection would
	// still carry the deadline, and its timeout cancels the request
	// mid-stream: clear it.
	_ = rc.SetReadDeadline(time.Time{})
	// A messages call written upstream that then fails before any
	// response (the worker hangs up during a long prefill, or the
	// connection resets) may still be billed: charge it max_tokens. A call
	// that never reached upstream is not charged.
	var sent atomic.Bool
	if maxTokens > 0 {
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			WroteRequest: func(i httptrace.WroteRequestInfo) {
				if i.Err == nil {
					sent.Store(true)
				}
			},
		}))
	}
	bodyLen := r.ContentLength
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Path, pr.Out.URL.RawPath = "/"+rest, ""
			pr.SetURL(target)
			h := pr.Out.Header
			h.Del("X-Api-Key")
			h.Del("Authorization")
			h.Del("Cookie")
			// The usage reader needs a plain body. With no Accept-Encoding
			// of the worker's, the transport asks for gzip itself and
			// decompresses before the reader sees it.
			h.Del("Accept-Encoding")
			if run.Credential == memory.CredentialOAuth {
				h.Set("Authorization", "Bearer "+secret)
				if b := h.Get("Anthropic-Beta"); !strings.Contains(b, oauthBeta) {
					h.Set("Anthropic-Beta", strings.TrimPrefix(b+","+oauthBeta, ","))
				}
			} else {
				h.Set("X-Api-Key", secret)
			}
		},
		Transport:     m.AnthropicTransport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			return m.watchResponse(run, resp, maxTokens)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				m.log().Warn("claude proxy", "run", run.ID, "err", err.Error())
			}
			if sent.Load() {
				// No model named in a response: priced at the dearest.
				m.recordUsage(run, usage{Input: bodyLen / inputBytesPerToken, Output: maxTokens})
			}
			refuse(w, http.StatusBadGateway, "upstream unreachable")
		},
	}
	rp.ServeHTTP(w, r)
}

// readMaxTokens reads a proxied request's body, bounded by maxRequestBody,
// puts it back for forwarding, and returns its max_tokens. When need is
// set, a body whose max_tokens is missing or not positive is refused with
// the status and message returned; the API would refuse it unbilled too.
func readMaxTokens(r *http.Request, need bool) (int64, int, string) {
	var b []byte
	var err error
	if r.ContentLength >= 0 {
		// Sized up front, so a large body is never held twice while a
		// growing buffer is copied. The caller refused one over the limit.
		b = make([]byte, r.ContentLength)
		_, err = io.ReadFull(r.Body, b)
	} else {
		b, err = io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	}
	if err != nil {
		return 0, http.StatusBadRequest, "unreadable request body"
	}
	if len(b) > maxRequestBody {
		return 0, http.StatusRequestEntityTooLarge, "request body too large"
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.ContentLength = int64(len(b))
	if !need {
		return 0, 0, ""
	}
	var body struct {
		MaxTokens int64 `json:"max_tokens"`
	}
	if json.Unmarshal(b, &body) != nil || body.MaxTokens <= 0 {
		return 0, http.StatusBadRequest, "a messages request needs a positive max_tokens"
	}
	return body.MaxTokens, 0, ""
}

// apiError is the Anthropic API's error body.
type apiError struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Details struct {
			ErrorCode string `json:"error_code"`
		} `json:"details"`
	} `json:"error"`
}

// exhaustedUntil reports whether an error response says the credential
// cannot spend, and when to try it again:
//
//   - out of credit balance: billing_error (402), or the 400 the API has
//     used for a credit balance too low; tried again at CreditsResetAt.
//   - at a spend limit: the 429 rate_limit_error whose details name
//     enforced_spend_limit_reached (the tier's monthly cap, sent with no
//     retry-after), or the 400 for a limit the organization or a workspace
//     set; tried again at SpendLimitResetAt.
//
// Messages are matched from their start, so text a worker put in its
// request and the API echoed back cannot trigger it.
func exhaustedUntil(status int, e apiError, now time.Time) (time.Time, bool) {
	invalid := status == http.StatusBadRequest && e.Error.Type == "invalid_request_error"
	switch {
	case status == http.StatusPaymentRequired || e.Error.Type == "billing_error",
		invalid && strings.HasPrefix(e.Error.Message, "Your credit balance is too low"):
		return CreditsResetAt(now), true
	case status == http.StatusTooManyRequests && e.Error.Type == "rate_limit_error" &&
		e.Error.Details.ErrorCode == "enforced_spend_limit_reached",
		invalid && strings.HasPrefix(e.Error.Message, "You have reached your specified"):
		return SpendLimitResetAt(now), true
	}
	return time.Time{}, false
}

// watchResponse acts on an error response that says the run's credential
// failed, and meters every other response's usage as it streams. maxTokens
// is the request's max_tokens, charged when the response ends without its
// final usage.
func (m *Manager) watchResponse(run memory.Run, resp *http.Response, maxTokens int64) error {
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(b), resp.Body), resp.Body}
		var e apiError
		_ = json.Unmarshal(b, &e)
		m.credentialFailed(run, resp.StatusCode, e)
		return nil
	}
	resp.Body = &usageReader{
		rc:        resp.Body,
		sse:       strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"),
		maxTokens: maxTokens,
		done: func(u usage) {
			m.recordUsage(run, u)
		},
	}
	return nil
}

// credentialFailed ends a run whose credential Claude refused. The API key
// out of credit or at a spend limit is marked exhausted until the date
// exhaustedUntil gives, and the run relaunches on the OAuth token as the
// same attempt; the OAuth token exhausted or refused leaves no working
// credential.
func (m *Manager) credentialFailed(run memory.Run, status int, e apiError) {
	ctx := context.Background()
	now := m.now()
	until, exhausted := exhaustedUntil(status, e, now)
	authn := status == http.StatusUnauthorized || e.Error.Type == "authentication_error"
	var v loop.VerdictInput
	var end memory.RunEnd
	switch {
	case run.Credential == memory.CredentialAPIKey && exhausted:
		if err := m.Store.SetAPIKeyExhaustedUntil(ctx, until, now); err != nil {
			m.log().Error("claude proxy: mark api key exhausted", "run", run.ID, "err", err.Error())
			return
		}
		v = loop.VerdictInput{Err: "API key out of credit or at a spend limit; relaunching on the OAuth token", SameAttempt: true}
		end = memory.RunEnd{Status: memory.RunFailed, Reason: memory.ReasonCredits}
	case run.Credential == memory.CredentialOAuth && (exhausted || authn):
		v = loop.VerdictInput{Err: errNoCredential.Reason + fmt.Sprintf(": the OAuth token got %d %s", status, oneLine(e.Error.Type, 60)), Escalate: true}
		end = memory.RunEnd{Status: memory.RunFailed, Reason: "credential"}
	default:
		return
	}
	v.RunID, v.Stage, v.Attempt = run.ID, config.Stage(run.Stage), run.Attempt
	if _, err := m.Verdicts.Verdict(ctx, v, end); err != nil {
		if !errors.Is(err, memory.ErrStale) {
			m.log().Error("claude proxy: end run", "run", run.ID, "err", err.Error())
		}
		return
	}
	m.log().Warn("claude credential failed", "run", run.ID, "credential", run.Credential, "status", status, "type", e.Error.Type)
	if err := m.destroy(ctx, run); err != nil {
		m.log().Warn("claude proxy: destroy", "run", run.ID, "err", err.Error())
	}
}

// usage is one response's token counts. Each field keeps the largest value
// seen, since a stream's message_delta repeats message_start's counts
// cumulatively.
type usage struct {
	Model      string
	Input      int64
	Output     int64
	CacheWrite int64
	CacheRead  int64
}

type usageJSON struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

func (u *usage) add(model string, j *usageJSON) {
	if model != "" {
		u.Model = model
	}
	if j == nil {
		return
	}
	u.Input = max(u.Input, j.InputTokens)
	u.Output = max(u.Output, j.OutputTokens)
	u.CacheWrite = max(u.CacheWrite, j.CacheCreationInputTokens)
	u.CacheRead = max(u.CacheRead, j.CacheReadInputTokens)
}

// usageReader passes a response through unchanged and reads its usage on
// the way: from each event of a stream, or from the whole body of a JSON
// response. done runs once, at EOF or Close.
type usageReader struct {
	rc        io.ReadCloser
	sse       bool
	maxTokens int64 // the request's max_tokens; 0 for count_tokens
	done      func(usage)

	u    usage
	buf  []byte // the JSON body, or the stream's unfinished line
	over bool   // buf passed its cap; the rest of it is skipped
	once sync.Once

	// A stream's output count arrives only in message_delta, near its
	// end. Until one does, deltaBytes keeps what an estimate needs: the
	// bytes of generated deltas, and of stream lines too long to parse.
	final      bool
	deltaBytes int64
}

func (r *usageReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	r.feed(p[:n])
	if err != nil {
		r.finish()
	}
	return n, err
}

func (r *usageReader) Close() error {
	r.finish()
	return r.rc.Close()
}

func (r *usageReader) feed(b []byte) {
	if !r.sse {
		if !r.over && len(r.buf)+len(b) > maxUsageBody {
			r.over, r.buf = true, nil
		}
		if !r.over {
			r.buf = append(r.buf, b...)
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			r.keep(b)
			return
		}
		r.keep(b[:i])
		if !r.over {
			r.event(r.buf)
		}
		r.buf, r.over, b = r.buf[:0], false, b[i+1:]
	}
}

func (r *usageReader) keep(b []byte) {
	if r.over {
		r.deltaBytes += int64(len(b))
		return
	}
	if len(r.buf)+len(b) > maxSSELine {
		r.deltaBytes += int64(len(r.buf) + len(b))
		r.over, r.buf = true, r.buf[:0]
		return
	}
	r.buf = append(r.buf, b...)
}

// event reads one stream line: message_start carries the model and the
// input counts, message_delta the running output count, and each
// content_block_delta the generated text an unfinished stream is
// estimated from.
func (r *usageReader) event(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
	if !ok {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Model string     `json:"model"`
			Usage *usageJSON `json:"usage"`
		} `json:"message"`
		Usage *usageJSON `json:"usage"`
		Delta struct {
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
		} `json:"delta"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &ev) != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		r.u.add(ev.Message.Model, ev.Message.Usage)
	case "message_delta":
		r.u.add("", ev.Usage)
		r.final = r.final || ev.Usage != nil
	case "content_block_delta":
		r.deltaBytes += int64(len(ev.Delta.Text) + len(ev.Delta.PartialJSON) + len(ev.Delta.Thinking) + len(ev.Delta.Signature))
	}
}

func (r *usageReader) finish() {
	r.once.Do(func() {
		if r.sse {
			if len(r.buf) > 0 && !r.over {
				r.event(r.buf)
			}
			// A stream cut off before its message_delta (a dropped
			// connection, or a worker hanging up on purpose) is still
			// billed for what was generated, thinking included, and an
			// omitted thinking block streams almost nothing: charge the
			// request's max_tokens, or the delta estimate if higher.
			if !r.final {
				est := (r.deltaBytes + streamDeltaBytesPerToken - 1) / streamDeltaBytesPerToken
				r.u.Output = max(r.u.Output, est, r.maxTokens)
			}
		} else {
			var body struct {
				Model string     `json:"model"`
				Usage *usageJSON `json:"usage"`
			}
			if r.over || json.Unmarshal(r.buf, &body) != nil || body.Usage == nil {
				// No readable usage (cut off, or past maxUsageBody):
				// charge max_tokens as output, at the dearest price.
				r.u.Output = max(r.u.Output, r.maxTokens)
			} else {
				r.u.add(body.Model, body.Usage)
			}
		}
		r.buf = nil
		if r.u != (usage{}) && r.done != nil {
			r.done(r.u)
		}
	})
}

// recordUsage adds a response's usage to its run and the month's spend,
// priced by the model the response names, or at the dearest listed price
// when that model has none.
func (m *Manager) recordUsage(run memory.Run, u usage) {
	p, ok := m.Spend.PriceFor(u.Model)
	if !ok {
		// The worker picks the model per request: never price an unlisted
		// one below the dearest listed.
		p, ok = m.Spend.Dearest()
		m.log().Warn("claude proxy: no price for the response's model; priced at the dearest listed", "run", run.ID, "model", u.Model)
	}
	if !ok {
		m.log().Error("claude proxy: no price; usage recorded at $0", "run", run.ID, "model", u.Model)
	}
	usd := p.USD(u.Input, u.Output, u.CacheWrite, u.CacheRead)
	in := u.Input + u.CacheWrite + u.CacheRead
	if err := m.Store.AddRunUsage(context.Background(), run.ID, usd, in, u.Output, m.now()); err != nil {
		m.log().Error("claude proxy: record usage", "run", run.ID, "err", err.Error())
	}
}
