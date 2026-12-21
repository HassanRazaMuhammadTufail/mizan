package envelope

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

// KeyService is the key encryption key (KEK): it hands out data keys and
// unwraps them, and never lets the KEK itself out. Transit implements it.
type KeyService interface {
	// DataKey returns a fresh 256-bit data key in plaintext and wrapped by
	// the KEK's latest version. The caller zeroes the plaintext after use.
	DataKey(ctx context.Context) (plaintext []byte, wrapped string, err error)
	// Unwrap returns the plaintext of a wrapped data key. The caller zeroes
	// it after use.
	Unwrap(ctx context.Context, wrapped string) ([]byte, error)
	// Rewrap re-wraps a wrapped data key under the KEK's latest version
	// without returning the plaintext.
	Rewrap(ctx context.Context, wrapped string) (string, error)
}

// Hasher computes a keyed hash whose key never leaves the key service.
// Transit implements it.
type Hasher interface {
	// HMAC returns HMAC-SHA256(input) under the given key version, or the
	// latest when keyVersion is 0, and the version used.
	HMAC(ctx context.Context, input []byte, keyVersion int) (version int, mac []byte, err error)
}

// Default transit keys, as deploy/openbao/init.sh creates them.
const (
	DefaultPIIKey   = "customers-pii"
	DefaultIndexKey = "customers-index"
)

// DefaultTimeout bounds each call to OpenBao when the config sets none.
const DefaultTimeout = 5 * time.Second

// TransitConfig says how to reach OpenBao. Token is a secret: the type's
// String, GoString and LogValue never print it.
type TransitConfig struct {
	Addr     string        // e.g. https://openbao:8200
	Token    string        // a token with the customers-pii policy only
	PIIKey   string        // transit key that wraps data keys, default DefaultPIIKey
	IndexKey string        // transit key for the blind index, default DefaultIndexKey
	Timeout  time.Duration // per request, default DefaultTimeout

	// AllowPlaintext permits an http:// address. The local OpenBao runs in
	// dev mode without TLS (ADR-007); nothing else may set this.
	AllowPlaintext bool
}

// LoadTransitConfig reads OPENBAO_ADDR, OPENBAO_TOKEN (or OPENBAO_TOKEN_FILE),
// OPENBAO_PII_KEY, OPENBAO_INDEX_KEY, OPENBAO_TIMEOUT and
// OPENBAO_ALLOW_PLAINTEXT through l. Problems are collected in l; check
// l.Err().
func LoadTransitConfig(l *config.Loader) TransitConfig {
	return TransitConfig{
		Addr:           l.Required("OPENBAO_ADDR"),
		Token:          l.Secret("OPENBAO_TOKEN"),
		PIIKey:         l.Optional("OPENBAO_PII_KEY", DefaultPIIKey),
		IndexKey:       l.Optional("OPENBAO_INDEX_KEY", DefaultIndexKey),
		Timeout:        l.Duration("OPENBAO_TIMEOUT", DefaultTimeout),
		AllowPlaintext: l.Optional("OPENBAO_ALLOW_PLAINTEXT", "false") == "true",
	}
}

func (c TransitConfig) String() string {
	return fmt.Sprintf("envelope.TransitConfig{Addr:%q PIIKey:%q IndexKey:%q Timeout:%s AllowPlaintext:%t Token:%s}",
		c.Addr, c.PIIKey, c.IndexKey, c.Timeout, c.AllowPlaintext, logging.Masked)
}

// GoString keeps %#v from printing the token.
func (c TransitConfig) GoString() string { return c.String() }

// LogValue keeps slog from printing the token.
func (c TransitConfig) LogValue() slog.Value {
	return slog.GroupValue(slog.String("addr", c.Addr), slog.String("pii_key", c.PIIKey),
		slog.String("index_key", c.IndexKey), slog.Duration("timeout", c.Timeout))
}

// Key names become URL path segments, so they are restricted.
var keyName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Transit is a KeyService and Hasher backed by OpenBao's transit engine,
// over its HTTP API. It keeps no data key between calls.
type Transit struct {
	datakeyURL string
	decryptURL string
	rewrapURL  string
	hmacURL    string
	token      string
	client     *http.Client
}

var (
	_ KeyService = (*Transit)(nil)
	_ Hasher     = (*Transit)(nil)
)

// NewTransit checks cfg and builds the client. It does not call OpenBao.
func NewTransit(cfg TransitConfig) (*Transit, error) {
	if cfg.PIIKey == "" {
		cfg.PIIKey = DefaultPIIKey
	}
	if cfg.IndexKey == "" {
		cfg.IndexKey = DefaultIndexKey
	}
	for _, k := range []string{cfg.PIIKey, cfg.IndexKey} {
		if !keyName.MatchString(k) {
			return nil, fmt.Errorf("envelope: invalid transit key name %q", k)
		}
	}
	if cfg.PIIKey == cfg.IndexKey {
		return nil, errors.New("envelope: the encryption key and the blind index key must differ")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("envelope: OpenBao token is empty")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	u, err := url.Parse(cfg.Addr)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("envelope: OPENBAO_ADDR must be a URL such as https://openbao:8200")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && cfg.AllowPlaintext:
	case u.Scheme == "http":
		return nil, errors.New("envelope: OPENBAO_ADDR must use https (plaintext is for the local dev server only)")
	default:
		return nil, fmt.Errorf("envelope: unsupported OPENBAO_ADDR scheme %q", u.Scheme)
	}
	base := strings.TrimRight(u.String(), "/") + "/v1/transit/"
	return &Transit{
		datakeyURL: base + "datakey/plaintext/" + cfg.PIIKey,
		decryptURL: base + "decrypt/" + cfg.PIIKey,
		rewrapURL:  base + "rewrap/" + cfg.PIIKey,
		hmacURL:    base + "hmac/" + cfg.IndexKey + "/sha2-256",
		token:      cfg.Token,
		client: &http.Client{
			Timeout: cfg.Timeout,
			// The token travels in a custom header, which Go would forward to
			// a redirect target on another host. OpenBao has no reason to
			// redirect these calls, so never follow one.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// dataKeyBits is the size of every data key: AES-256.
const dataKeyBits = 256

// DataKey asks transit for a fresh data key. OpenBao generates it, returns
// it once in plaintext and wrapped under the KEK's latest version, and does
// not keep it.
func (t *Transit) DataKey(ctx context.Context) ([]byte, string, error) {
	var out struct {
		Data struct {
			Plaintext  json.RawMessage `json:"plaintext"`
			Ciphertext string          `json:"ciphertext"`
		} `json:"data"`
	}
	raw, err := t.call(ctx, "datakey", t.datakeyURL, map[string]any{"bits": dataKeyBits})
	if err != nil {
		return nil, "", err
	}
	defer zero(raw)
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, "", errors.New("envelope: transit datakey: malformed response")
	}
	defer zero(out.Data.Plaintext)
	key, err := decodeKey(out.Data.Plaintext)
	if err != nil {
		return nil, "", fmt.Errorf("envelope: transit datakey: %w", err)
	}
	if _, err := parseVaultValue(out.Data.Ciphertext); err != nil {
		zero(key)
		return nil, "", fmt.Errorf("envelope: transit datakey: wrapped key: %w", err)
	}
	return key, out.Data.Ciphertext, nil
}

// Unwrap asks transit to decrypt a wrapped data key.
func (t *Transit) Unwrap(ctx context.Context, wrapped string) ([]byte, error) {
	if _, err := parseVaultValue(wrapped); err != nil {
		return nil, fmt.Errorf("envelope: wrapped key: %w", err)
	}
	var out struct {
		Data struct {
			Plaintext json.RawMessage `json:"plaintext"`
		} `json:"data"`
	}
	raw, err := t.call(ctx, "decrypt", t.decryptURL, map[string]any{"ciphertext": wrapped})
	if err != nil {
		return nil, err
	}
	defer zero(raw)
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("envelope: transit decrypt: malformed response")
	}
	defer zero(out.Data.Plaintext)
	key, err := decodeKey(out.Data.Plaintext)
	if err != nil {
		return nil, fmt.Errorf("envelope: transit decrypt: %w", err)
	}
	return key, nil
}

// Rewrap asks transit to re-wrap a data key under the KEK's latest version.
// The plaintext data key stays inside OpenBao.
func (t *Transit) Rewrap(ctx context.Context, wrapped string) (string, error) {
	if _, err := parseVaultValue(wrapped); err != nil {
		return "", fmt.Errorf("envelope: wrapped key: %w", err)
	}
	var out struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	raw, err := t.call(ctx, "rewrap", t.rewrapURL, map[string]any{"ciphertext": wrapped})
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", errors.New("envelope: transit rewrap: malformed response")
	}
	if _, err := parseVaultValue(out.Data.Ciphertext); err != nil {
		return "", fmt.Errorf("envelope: transit rewrap: %w", err)
	}
	return out.Data.Ciphertext, nil
}

// HMAC asks transit for HMAC-SHA256(input) under the blind index key. The
// input (a normalised ID number) is sent to OpenBao; the HMAC key never
// leaves it.
func (t *Transit) HMAC(ctx context.Context, input []byte, keyVersion int) (int, []byte, error) {
	if len(input) == 0 {
		return 0, nil, errors.New("envelope: nothing to hash")
	}
	if keyVersion < 0 {
		return 0, nil, errors.New("envelope: negative key version")
	}
	in := map[string]any{"input": base64.StdEncoding.EncodeToString(input)}
	if keyVersion > 0 {
		in["key_version"] = keyVersion
	}
	var out struct {
		Data struct {
			HMAC string `json:"hmac"`
		} `json:"data"`
	}
	raw, err := t.call(ctx, "hmac", t.hmacURL, in)
	if err != nil {
		return 0, nil, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, nil, errors.New("envelope: transit hmac: malformed response")
	}
	v, err := parseVaultValue(out.Data.HMAC)
	if err != nil {
		return 0, nil, fmt.Errorf("envelope: transit hmac: %w", err)
	}
	if keyVersion > 0 && v.version != keyVersion {
		return 0, nil, fmt.Errorf("envelope: transit hmac: asked for key version %d, got %d", keyVersion, v.version)
	}
	if len(v.data) != 32 {
		return 0, nil, fmt.Errorf("envelope: transit hmac: %d bytes, want 32", len(v.data))
	}
	return v.version, v.data, nil
}

// TransitError is a non-2xx answer from OpenBao. A tampered wrapped key
// comes back from decrypt as HTTP 400; a token without the right policy as
// HTTP 403.
type TransitError struct {
	Op       string   // "datakey", "decrypt", "rewrap" or "hmac"
	Status   int      // HTTP status
	Messages []string // OpenBao's "errors", with the token masked
}

func (e *TransitError) Error() string {
	msg := strings.Join(e.Messages, "; ")
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("envelope: transit %s: HTTP %d: %s", e.Op, e.Status, msg)
}

// maxBody caps what is read from OpenBao.
const maxBody = 1 << 20

// call posts in to endpoint and returns the raw 2xx body. The caller zeroes
// it when it holds key material.
func (t *Transit) call(ctx context.Context, op, endpoint string, in any) ([]byte, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("envelope: transit %s: %w", op, err)
	}
	// The request may carry an ID number (hmac); clear our copy once sent.
	defer zero(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("envelope: transit %s: %w", op, err)
	}
	req.Header.Set("X-Vault-Token", t.token)
	req.Header.Set("X-Vault-Request", "true")
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		// *url.Error names the method and URL only; the token is in a header.
		return nil, fmt.Errorf("envelope: transit %s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("envelope: transit %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msgs := t.errorMessages(raw)
		zero(raw)
		return nil, &TransitError{Op: op, Status: resp.StatusCode, Messages: msgs}
	}
	return raw, nil
}

// errorMessages extracts OpenBao's error list, masks the token wherever it
// appears and keeps each message short.
func (t *Transit) errorMessages(raw []byte) []string {
	var e struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	msgs := make([]string, 0, len(e.Errors))
	for _, m := range e.Errors {
		m = strings.ReplaceAll(m, t.token, logging.Masked)
		if len(m) > 200 {
			m = m[:200] + "..."
		}
		msgs = append(msgs, m)
	}
	return msgs
}

// decodeKey turns a JSON string of base64 (still quoted, as a RawMessage)
// into a 32-byte key in a buffer the caller owns and zeroes. Going through
// RawMessage rather than a Go string keeps the base64 text in a []byte that
// can be zeroed too.
func decodeKey(quoted json.RawMessage) ([]byte, error) {
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return nil, errors.New("response has no data key")
	}
	b64 := quoted[1 : len(quoted)-1]
	key := make([]byte, base64.StdEncoding.DecodedLen(len(b64)))
	n, err := base64.StdEncoding.Decode(key, b64)
	if err != nil || n != dataKeyBits/8 {
		zero(key)
		return nil, errors.New("data key is not 32 bytes of base64")
	}
	return key[:n], nil
}

// vaultValue is OpenBao's "vault:v<N>:<base64>" form, used for wrapped keys
// and HMACs.
type vaultValue struct {
	version int
	data    []byte
}

func parseVaultValue(s string) (vaultValue, error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 || parts[0] != "vault" || !strings.HasPrefix(parts[1], "v") {
		return vaultValue{}, errors.New("not in vault:v<N>:<base64> form")
	}
	version, err := strconv.Atoi(parts[1][1:])
	if err != nil || version < 1 {
		return vaultValue{}, errors.New("invalid key version")
	}
	data, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(data) == 0 {
		return vaultValue{}, errors.New("not valid base64")
	}
	return vaultValue{version: version, data: data}, nil
}

// zero overwrites b. Best effort only: see the package comment.
func zero(b []byte) {
	clear(b)
}
