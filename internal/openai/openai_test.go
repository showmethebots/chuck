package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func ask(t *testing.T, h http.HandlerFunc) (Answer, error) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := &Client{Key: "sk-secret", base: srv.URL}
	return c.Ask(context.Background(), Request{Model: "m", Effort: "medium", System: "sys", User: "usr",
		Schema: json.RawMessage(`{"type":"object"}`), MaxOutput: 100})
}

func say(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestAskSendsOneStrictStatelessCall(t *testing.T) {
	var got map[string]any
	a, err := ask(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer sk-secret" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, `{"status":"completed","output":[{"type":"reasoning"},{"type":"message","content":[{"type":"output_text","text":"{\"a\":1}"}]}],
			"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200,"cache_write_tokens":300},"output_tokens":50}}`)
	})
	if err != nil || string(a.JSON) != `{"a":1}` {
		t.Fatalf("%s %v", a.JSON, err)
	}
	if *a.Usage != (Usage{Input: 500, CacheRead: 200, CacheWrite: 300, Output: 50}) {
		t.Errorf("%+v", *a.Usage)
	}
	if got["store"] != false || got["tools"] != nil || got["max_output_tokens"] != 100.0 {
		t.Errorf("%v", got)
	}
	f := got["text"].(map[string]any)["format"].(map[string]any)
	if f["type"] != "json_schema" || f["strict"] != true || f["schema"] == nil {
		t.Errorf("%v", f)
	}
}

func TestAskFailures(t *testing.T) {
	const usage = `,"usage":{"input_tokens":10,"output_tokens":5}`
	for _, c := range []struct {
		name          string
		h             http.HandlerFunc
		want          string
		notSent, used bool
	}{
		{"refused key", say(401, `{"error":{"code":"invalid_api_key","message":"sk-secret is wrong"}}`), "OpenAI answered 401 (invalid_api_key)", true, false},
		{"odd code", say(429, `{"error":{"code":"<b>x</b>"}}`), "OpenAI answered 429", true, false},
		{"server error", say(500, `oops`), "OpenAI answered 500", false, false},
		{"a redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/responses" {
				t.Error("followed a redirect")
			}
			http.Redirect(w, r, "/else", http.StatusTemporaryRedirect)
		}, "OpenAI answered 307", true, false},
		{"not JSON", say(200, `<html>`), "not JSON", false, false},
		{"no room", say(200, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`+usage+`}`), "ran out of room", false, true},
		{"failed", say(200, `{"status":"failed"`+usage+`}`), "did not finish", false, true},
		{"declined", say(200, `{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}]`+usage+`}`), "declined", false, true},
		{"empty", say(200, `{"status":"completed","output":[]`+usage+`}`), "no answer", false, true},
		{"too long", say(200, strings.Repeat("x", maxAnswer+1)), "cut or too long", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, err := ask(t, c.h)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("err = %v", err)
			}
			var ns *NotSent
			if errors.As(err, &ns) != c.notSent || (a.Usage != nil) != c.used || a.JSON != nil {
				t.Errorf("not sent %v, %+v", errors.As(err, &ns), a)
			}
		})
	}
}
