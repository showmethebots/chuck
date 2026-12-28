// Package openai makes the one call chuck makes to OpenAI: the warden's
// review (#200). It asks the Responses API for one strict JSON answer, with
// no tools and nothing stored, and says what the call used, so its cost is
// counted. The key stays in chuck and goes nowhere but Base.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Base is OpenAI's API. It is fixed in code, so no setting can send the key
// or a repo's diff anywhere else.
const Base = "https://api.openai.com"

// maxAnswer bounds the body read back.
const maxAnswer = 2 << 20

// Timeout bounds one call, reasoning included.
const Timeout = 10 * time.Minute

// Client calls OpenAI with one key.
type Client struct {
	Key string
	// HTTP is replaced in tests; nil is a client that follows no redirect.
	HTTP *http.Client
	base string // tests only
}

// Request is one question.
type Request struct {
	Model, Effort string
	System, User  string
	Schema        json.RawMessage
	MaxOutput     int64 // reasoning and answer together
}

// Usage is what a call used, in tokens. Input counts neither CacheRead nor
// CacheWrite.
type Usage struct {
	Input, CacheRead, CacheWrite, Output int64
}

// Answer is what came back. Usage is nil when OpenAI did not say, which
// means the caller must assume the most it allowed.
type Answer struct {
	JSON  []byte
	Usage *Usage
}

// NotSent is an error from a call OpenAI refused, or that never reached it,
// so nothing was used.
type NotSent struct{ Err error }

func (e *NotSent) Error() string { return e.Err.Error() }
func (e *NotSent) Unwrap() error { return e.Err }

var noRedirect = &http.Client{
	Timeout:       Timeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Ask sends one request. An error is in fixed words and never holds the
// key, the prompt or OpenAI's text.
func (c *Client) Ask(ctx context.Context, r Request) (Answer, error) {
	body, err := json.Marshal(map[string]any{
		"model": r.Model,
		"input": []map[string]string{{"role": "system", "content": r.System}, {"role": "user", "content": r.User}},
		"text": map[string]any{"format": map[string]any{
			"type": "json_schema", "name": "warden", "strict": true, "schema": r.Schema}},
		"reasoning":         map[string]string{"effort": r.Effort},
		"max_output_tokens": r.MaxOutput,
		"service_tier":      "default",
		"store":             false,
	})
	if err != nil {
		return Answer{}, &NotSent{errors.New("the request could not be encoded")}
	}
	base := c.base
	if base == "" {
		base = Base
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/responses", bytes.NewReader(body))
	if err != nil {
		return Answer{}, &NotSent{errors.New("the request could not be built")}
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	h := c.HTTP
	if h == nil {
		h = noRedirect
	}
	resp, err := h.Do(req)
	if err != nil {
		// It may have been sent: the caller counts it as used.
		return Answer{}, errors.New("OpenAI could not be reached, or did not answer in time")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if resp.StatusCode != http.StatusOK {
		e := fmt.Errorf("OpenAI answered %d%s", resp.StatusCode, codeOf(raw))
		if resp.StatusCode < 500 {
			return Answer{}, &NotSent{e}
		}
		return Answer{}, e
	}
	if err != nil || len(raw) > maxAnswer {
		return Answer{}, errors.New("OpenAI's answer was cut or too long")
	}
	var out struct {
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage *struct {
			Input   int64 `json:"input_tokens"`
			Details struct {
				Cached  int64 `json:"cached_tokens"`
				Written int64 `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
			Output int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return Answer{}, errors.New("OpenAI's answer was not JSON")
	}
	var a Answer
	if u := out.Usage; u != nil && u.Input >= 0 && u.Output >= 0 && u.Details.Cached >= 0 && u.Details.Written >= 0 {
		a.Usage = &Usage{Input: max(0, u.Input-u.Details.Cached-u.Details.Written), CacheRead: u.Details.Cached,
			CacheWrite: u.Details.Written, Output: u.Output}
	}
	if out.Status != "completed" {
		if out.IncompleteDetails != nil && out.IncompleteDetails.Reason == "max_output_tokens" {
			return a, errors.New("the reviewer ran out of room to answer")
		}
		return a, errors.New("the reviewer did not finish")
	}
	var text []byte
	for _, it := range out.Output {
		if it.Type != "message" {
			continue
		}
		for _, c := range it.Content {
			switch c.Type {
			case "output_text":
				text = append(text, c.Text...)
			case "refusal":
				return a, errors.New("the reviewer declined to answer")
			}
		}
	}
	if len(text) == 0 {
		return a, errors.New("the reviewer gave no answer")
	}
	a.JSON = text
	return a, nil
}

// codeOf is OpenAI's error code, when it is a plain identifier.
func codeOf(raw []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error.Code == "" || len(e.Error.Code) > 60 {
		return ""
	}
	for _, r := range e.Error.Code {
		if (r < 'a' || r > 'z') && r != '_' && (r < '0' || r > '9') {
			return ""
		}
	}
	return " (" + e.Error.Code + ")"
}
