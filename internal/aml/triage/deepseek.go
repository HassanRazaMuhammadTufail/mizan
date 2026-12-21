package triage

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

// DeepSeek defaults. The API is OpenAI-compatible: POST
// {base}/chat/completions with a bearer key.
const (
	DeepSeekBaseURL = "https://api.deepseek.com"
	DeepSeekModel   = "deepseek-flash"
)

// DeepSeekConfig configures the DeepSeek adapter.
type DeepSeekConfig struct {
	// APIKey is the secret. It is sent only in the Authorization header
	// and appears in no error, log line or String().
	APIKey  string
	BaseURL string // [DeepSeekBaseURL]; must be https unless AllowInsecureForTests
	Model   string // [DeepSeekModel]
	// HTTPClient is optional; its timeout is the worker's per-call one.
	HTTPClient *http.Client
	// AllowInsecureForTests permits an http:// base URL (httptest).
	AllowInsecureForTests bool
}

// DeepSeek is the DeepSeek chat completions adapter.
type DeepSeek struct {
	key      string
	endpoint string
	model    string
	client   *http.Client
}

// NewDeepSeek checks c and returns the adapter. It makes no call.
func NewDeepSeek(c DeepSeekConfig) (*DeepSeek, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("triage: deepseek: an API key is required")
	}
	if strings.ContainsAny(c.APIKey, "\r\n \t") {
		return nil, errors.New("triage: deepseek: the API key contains whitespace")
	}
	if c.BaseURL == "" {
		c.BaseURL = DeepSeekBaseURL
	}
	if c.Model == "" {
		c.Model = DeepSeekModel
	}
	u, err := url.Parse(c.BaseURL)
	schemeOK := u != nil && (u.Scheme == "https" || (c.AllowInsecureForTests && u.Scheme == "http"))
	if err != nil || !schemeOK || u.Host == "" {
		return nil, errors.New("triage: deepseek: the base URL must be https://host[/path]")
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &DeepSeek{key: c.APIKey, endpoint: strings.TrimRight(c.BaseURL, "/") + "/chat/completions",
		model: c.Model, client: c.HTTPClient}, nil
}

// Name implements Model.
func (d *DeepSeek) Name() string { return "deepseek/" + d.model }

// String never shows the key.
func (d *DeepSeek) String() string { return "DeepSeek{" + d.Name() + " " + d.endpoint + "}" }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string            `json:"model"`
	Messages       []chatMessage     `json:"messages"`
	ResponseFormat map[string]string `json:"response_format"`
	Thinking       map[string]string `json:"thinking"`
	Temperature    float64           `json:"temperature"`
	MaxTokens      int               `json:"max_tokens"`
	Stream         bool              `json:"stream"`
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// Complete implements Model: one non-streaming chat completion in JSON
// output mode, temperature 0, thinking disabled.
func (d *DeepSeek) Complete(ctx context.Context, r Request) (Response, error) {
	body, err := json.Marshal(chatRequest{
		Model:          d.model,
		Messages:       []chatMessage{{Role: "system", Content: r.System}, {Role: "user", Content: r.User}},
		ResponseFormat: map[string]string{"type": "json_object"},
		Thinking:       map[string]string{"type": "disabled"},
		MaxTokens:      r.MaxTokens,
	})
	if err != nil {
		return Response{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint, bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := d.client.Do(req) // #nosec G704 -- the endpoint is fixed configuration, not request data
	if err != nil {
		// The transport error names the host, never the key or the body.
		if ctx.Err() != nil {
			return Response{}, Transient(ctx.Err())
		}
		return Response{}, Transient(fmt.Errorf("deepseek: %w", scrub(err)))
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Response{}, Transient(fmt.Errorf("deepseek: reading the response: %w", err))
	}
	if err := statusError(resp.StatusCode); err != nil {
		return Response{}, err
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil || len(cr.Choices) == 0 {
		return Response{}, Transient(errors.New("deepseek: the response is not a chat completion"))
	}
	c := cr.Choices[0]
	if c.FinishReason == "insufficient_system_resource" {
		return Response{}, Transient(errors.New("deepseek: insufficient system resource"))
	}
	return Response{Content: c.Message.Content, FinishReason: c.FinishReason, Model: cr.Model,
		PromptTokens: cr.Usage.PromptTokens, CompletionTokens: cr.Usage.CompletionTokens}, nil
}

// statusError classifies an HTTP status. The body is never included: it
// could echo the request.
func statusError(code int) error {
	switch {
	case code == http.StatusOK:
		return nil
	case code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code >= 500:
		return Transient(fmt.Errorf("deepseek: HTTP %d", code))
	case code == http.StatusBadRequest || code == http.StatusRequestEntityTooLarge || code == http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: deepseek: HTTP %d", ErrRejected, code)
	default: // 401 bad key, 402 no balance, 403, 404 wrong model or URL
		return fmt.Errorf("deepseek: HTTP %d (check the key, balance, model and base URL)", code)
	}
}

// scrub keeps a transport error's kind but drops anything that could carry
// a header.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s %s: %w", ue.Op, redactURL(ue.URL), ue.Err)
	}
	return err
}

func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "(url)"
	}
	u.User, u.RawQuery = nil, ""
	return u.String()
}
