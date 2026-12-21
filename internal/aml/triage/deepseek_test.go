package triage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// testKey is not a real key; nothing in these tests leaves the machine
// (httptest serves on loopback).
const testKey = "placeholder-for-tests" //nolint:gosec // not a credential

func deepseek(t *testing.T, h http.HandlerFunc) *DeepSeek {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	d, err := NewDeepSeek(DeepSeekConfig{APIKey: testKey, BaseURL: srv.URL + "/", AllowInsecureForTests: true})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeepSeekRequestAndResponse(t *testing.T) {
	var got map[string]any
	d := deepseek(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad request line or headers", http.StatusTeapot)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","model":"deepseek-flash","choices":[{"index":0,
			"finish_reason":"stop","message":{"role":"assistant","content":"{\"ok\":true}"}}],
			"usage":{"prompt_tokens":321,"completion_tokens":45,"total_tokens":366}}`)
	})
	resp, err := d.Complete(context.Background(), Request{System: "sys", User: "usr", MaxTokens: 77})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != `{"ok":true}` || resp.FinishReason != "stop" || resp.PromptTokens != 321 ||
		resp.CompletionTokens != 45 || resp.Model != "deepseek-flash" {
		t.Fatalf("%+v", resp)
	}
	msgs, _ := got["messages"].([]any)
	if got["model"] != DeepSeekModel || got["stream"] != false || got["temperature"] != 0.0 || got["max_tokens"] != 77.0 ||
		fmt.Sprint(got["response_format"]) != "map[type:json_object]" || fmt.Sprint(got["thinking"]) != "map[type:disabled]" ||
		len(msgs) != 2 || fmt.Sprint(msgs[0]) != "map[content:sys role:system]" || fmt.Sprint(msgs[1]) != "map[content:usr role:user]" {
		t.Fatalf("request body %v", got)
	}
	if d.Name() != "deepseek/deepseek-flash" || strings.Contains(d.String(), testKey) {
		t.Fatal(d.String())
	}
}

func TestDeepSeekErrors(t *testing.T) {
	for _, c := range []struct {
		status    int
		body      string
		transient bool
		rejected  bool
	}{
		{429, `{"error":{"message":"rate limited"}}`, true, false},
		{500, ``, true, false},
		{503, ``, true, false},
		{400, `{"error":{"message":"echo: ` + testKey + `"}}`, false, true},
		{422, ``, false, true},
		{401, `{"error":{"message":"bad key ` + testKey + `"}}`, false, false},
		{402, ``, false, false},
		{200, `not json`, true, false},
		{200, `{"choices":[{"finish_reason":"insufficient_system_resource","message":{"content":""}}]}`, true, false},
	} {
		d := deepseek(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		})
		_, err := d.Complete(context.Background(), Request{System: "s", User: "u"})
		if err == nil {
			t.Fatalf("%d %s: no error", c.status, c.body)
		}
		if errors.Is(err, ErrTransient) != c.transient || errors.Is(err, ErrRejected) != c.rejected {
			t.Errorf("%d: %v (transient %v rejected %v)", c.status, err, errors.Is(err, ErrTransient), errors.Is(err, ErrRejected))
		}
		if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "echo") {
			t.Errorf("%d: error carries the key or the body: %v", c.status, err)
		}
	}
}

func TestDeepSeekConfig(t *testing.T) {
	for name, c := range map[string]DeepSeekConfig{
		"no key":        {},
		"blank key":     {APIKey: "  "},
		"key with nl":   {APIKey: "place\nholder"},
		"plain http":    {APIKey: testKey, BaseURL: "http://api.deepseek.com"},
		"not a url":     {APIKey: testKey, BaseURL: "::"},
		"relative path": {APIKey: testKey, BaseURL: "/v1"},
	} {
		if _, err := NewDeepSeek(c); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: error carries the key", name)
		}
	}
	d, err := NewDeepSeek(DeepSeekConfig{APIKey: testKey})
	if err != nil || d.endpoint != "https://api.deepseek.com/chat/completions" {
		t.Fatalf("%v %v", d, err)
	}
}

// TestDeepSeekThroughWorker runs the worker against a local stand-in for
// the provider: the whole path, adapter included, with no network.
func TestDeepSeekThroughWorker(t *testing.T) {
	d := deepseek(t, func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			w.WriteHeader(400)
			return
		}
		ans, err := DefaultFakeAnswer(Request{System: req.Messages[0].Content, User: req.Messages[1].Content})
		if err != nil {
			w.WriteHeader(400)
			return
		}
		b, _ := json.Marshal(map[string]any{"model": "deepseek-flash", "choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": ans.Content}}},
			"usage": map[string]any{"prompt_tokens": 900, "completion_tokens": 80}})
		_, _ = w.Write(b)
	})
	m := newMem()
	a := structuring(m, "cust-00017", 12)
	runOnce(t, worker(t, m, d, nil))
	dr := m.draft(t, a)
	if dr.Outcome != "drafted" || dr.RiskLevel != "high" || dr.RecommendedAction != "escalate" ||
		dr.Model != "deepseek/deepseek-flash" || dr.PromptTokens != 900 || m.tokens != 980 {
		t.Fatalf("%+v tokens %d", dr, m.tokens)
	}
}
