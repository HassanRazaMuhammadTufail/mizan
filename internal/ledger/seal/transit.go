// Package seal signs the ledger's day seals with a key held outside the
// database, and verifies those signatures.
//
// Closing a business day writes a chained digest of the day into
// ledger.day_seals (migrations/ledger/00001_ledger_schema_v2.sql). Someone
// with owner rights could rewrite a closed day and recompute every digest
// after it; verify_ledger() would not notice. A signature by a key the
// database never sees is what makes that detectable (ADR-005, ADR-007). The
// key lives in OpenBao's transit engine: the ledger can ask OpenBao to sign
// and verify, but can never read the key.
package seal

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

// Signer signs and verifies seal digests. sig is OpenBao's signature form,
// "vault:v<keyVersion>:<base64>".
type Signer interface {
	Sign(ctx context.Context, digest []byte) (sig string, keyVersion int, err error)
	Verify(ctx context.Context, digest []byte, sig string) (bool, error)
}

// DefaultKey is the transit key compose creates (deploy/openbao/init.sh).
const DefaultKey = "ledger-seal"

// DefaultTimeout bounds each call to OpenBao when the config sets none.
const DefaultTimeout = 5 * time.Second

// TransitConfig says how to reach OpenBao. Token is a secret: the type's
// String, GoString and LogValue never print it.
type TransitConfig struct {
	Addr    string        // e.g. https://openbao:8200
	Token   string        // a token with the ledger-seal policy only
	Key     string        // transit key name, default DefaultKey
	Timeout time.Duration // per request, default DefaultTimeout

	// AllowPlaintext permits an http:// address. The local OpenBao runs in
	// dev mode without TLS (ADR-007); nothing else may set this.
	AllowPlaintext bool
}

// LoadTransitConfig reads OPENBAO_ADDR, OPENBAO_TOKEN (or OPENBAO_TOKEN_FILE),
// OPENBAO_SEAL_KEY, OPENBAO_TIMEOUT and OPENBAO_ALLOW_PLAINTEXT through l.
// Problems are collected in l; check l.Err().
func LoadTransitConfig(l *config.Loader) TransitConfig {
	return TransitConfig{
		Addr:           l.Required("OPENBAO_ADDR"),
		Token:          l.Secret("OPENBAO_TOKEN"),
		Key:            l.Optional("OPENBAO_SEAL_KEY", DefaultKey),
		Timeout:        l.Duration("OPENBAO_TIMEOUT", DefaultTimeout),
		AllowPlaintext: l.Optional("OPENBAO_ALLOW_PLAINTEXT", "false") == "true",
	}
}

func (c TransitConfig) String() string {
	return fmt.Sprintf("seal.TransitConfig{Addr:%q Key:%q Timeout:%s AllowPlaintext:%t Token:%s}",
		c.Addr, c.Key, c.Timeout, c.AllowPlaintext, logging.Masked)
}

// GoString keeps %#v from printing the token.
func (c TransitConfig) GoString() string { return c.String() }

// LogValue keeps slog from printing the token.
func (c TransitConfig) LogValue() slog.Value {
	return slog.GroupValue(slog.String("addr", c.Addr), slog.String("key", c.Key),
		slog.Duration("timeout", c.Timeout))
}

// Key names become URL path segments, so they are restricted.
var keyName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Transit is a Signer backed by OpenBao's transit engine, over its HTTP API.
type Transit struct {
	signURL   string
	verifyURL string
	token     string
	key       string
	client    *http.Client
}

var _ Signer = (*Transit)(nil)

// NewTransit checks cfg and builds the client. It does not call OpenBao.
func NewTransit(cfg TransitConfig) (*Transit, error) {
	if cfg.Key == "" {
		cfg.Key = DefaultKey
	}
	if !keyName.MatchString(cfg.Key) {
		return nil, fmt.Errorf("seal: invalid transit key name %q", cfg.Key)
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("seal: OpenBao token is empty")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	u, err := url.Parse(cfg.Addr)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("seal: OPENBAO_ADDR must be a URL such as https://openbao:8200")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && cfg.AllowPlaintext:
	case u.Scheme == "http":
		return nil, errors.New("seal: OPENBAO_ADDR must use https (plaintext is for the local dev server only)")
	default:
		return nil, fmt.Errorf("seal: unsupported OPENBAO_ADDR scheme %q", u.Scheme)
	}
	base := strings.TrimRight(u.String(), "/") + "/v1/transit/"
	return &Transit{
		signURL:   base + "sign/" + cfg.Key,
		verifyURL: base + "verify/" + cfg.Key,
		token:     cfg.Token,
		key:       cfg.Key,
		client: &http.Client{
			Timeout: cfg.Timeout,
			// The token travels in a custom header, which Go would forward to
			// a redirect target on another host. OpenBao has no reason to
			// redirect these calls, so never follow one.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Key returns the transit key name signatures are made with.
func (t *Transit) Key() string { return t.key }

// Sign signs digest with the transit key and returns the signature and the
// key version that made it.
func (t *Transit) Sign(ctx context.Context, digest []byte) (string, int, error) {
	if len(digest) == 0 {
		return "", 0, errors.New("seal: nothing to sign")
	}
	var out struct {
		Data struct {
			Signature  string `json:"signature"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	in := map[string]string{"input": base64.StdEncoding.EncodeToString(digest)}
	if err := t.call(ctx, "sign", t.signURL, in, &out); err != nil {
		return "", 0, err
	}
	version, _, err := ParseSignature(out.Data.Signature)
	if err != nil {
		return "", 0, fmt.Errorf("seal: transit sign: %w", err)
	}
	if out.Data.KeyVersion != 0 && out.Data.KeyVersion != version {
		return "", 0, fmt.Errorf("seal: transit sign: key_version %d does not match signature version %d",
			out.Data.KeyVersion, version)
	}
	return out.Data.Signature, version, nil
}

// Verify asks OpenBao whether sig is a valid signature of digest by the
// transit key. A signature OpenBao refuses as malformed (HTTP 400) is
// returned as an error of type *TransitError.
func (t *Transit) Verify(ctx context.Context, digest []byte, sig string) (bool, error) {
	var out struct {
		Data struct {
			Valid *bool `json:"valid"`
		} `json:"data"`
	}
	in := map[string]string{
		"input":     base64.StdEncoding.EncodeToString(digest),
		"signature": sig,
	}
	if err := t.call(ctx, "verify", t.verifyURL, in, &out); err != nil {
		return false, err
	}
	if out.Data.Valid == nil {
		return false, errors.New("seal: transit verify: response has no result")
	}
	return *out.Data.Valid, nil
}

// TransitError is a non-2xx answer from OpenBao.
type TransitError struct {
	Op       string   // "sign" or "verify"
	Status   int      // HTTP status
	Messages []string // OpenBao's "errors", with the token masked
}

func (e *TransitError) Error() string {
	msg := strings.Join(e.Messages, "; ")
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("seal: transit %s: HTTP %d: %s", e.Op, e.Status, msg)
}

// maxBody caps what is read from OpenBao.
const maxBody = 1 << 20

func (t *Transit) call(ctx context.Context, op, endpoint string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("seal: transit %s: %w", op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("seal: transit %s: %w", op, err)
	}
	req.Header.Set("X-Vault-Token", t.token)
	req.Header.Set("X-Vault-Request", "true")
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		// *url.Error names the method and URL only; the token is in a header.
		return fmt.Errorf("seal: transit %s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("seal: transit %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &TransitError{Op: op, Status: resp.StatusCode, Messages: t.errorMessages(raw)}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("seal: transit %s: malformed response", op)
	}
	return nil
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

// ParseSignature splits OpenBao's "vault:v<N>:<base64>" form into the key
// version and the raw signature bytes, which is how seal_signatures stores
// them.
func ParseSignature(sig string) (version int, raw []byte, err error) {
	parts := strings.SplitN(sig, ":", 3)
	if len(parts) != 3 || parts[0] != "vault" || !strings.HasPrefix(parts[1], "v") {
		return 0, nil, errors.New("signature is not in vault:v<N>:<base64> form")
	}
	version, err = strconv.Atoi(parts[1][1:])
	if err != nil || version < 1 {
		return 0, nil, errors.New("signature has an invalid key version")
	}
	raw, err = base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(raw) == 0 {
		return 0, nil, errors.New("signature is not valid base64")
	}
	return version, raw, nil
}

// FormatSignature is the inverse of ParseSignature.
func FormatSignature(version int, raw []byte) string {
	return "vault:v" + strconv.Itoa(version) + ":" + base64.StdEncoding.EncodeToString(raw)
}

// KeyID is what seal_signatures.key_id holds: the transit key and version,
// e.g. "ledger-seal:v1".
func KeyID(key string, version int) string {
	return key + ":v" + strconv.Itoa(version)
}

// ParseKeyID is the inverse of KeyID.
func ParseKeyID(id string) (key string, version int, err error) {
	i := strings.LastIndex(id, ":v")
	if i <= 0 {
		return "", 0, fmt.Errorf("key id %q is not <key>:v<N>", id)
	}
	version, err = strconv.Atoi(id[i+2:])
	if err != nil || version < 1 {
		return "", 0, fmt.Errorf("key id %q has an invalid version", id)
	}
	return id[:i], version, nil
}
