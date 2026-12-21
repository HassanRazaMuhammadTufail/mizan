package seal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

// The token the fake OpenBao accepts. Not a real credential.
const fakeAuth = "fake-openbao-auth-5ecr3t"

// fakeTransit imitates OpenBao's transit sign and verify endpoints for one
// ed25519 key, version 1.
type fakeTransit struct {
	priv    ed25519.PrivateKey
	pub     ed25519.PublicKey
	key     string
	calls   atomic.Int32
	lastTok atomic.Value // string
}

func newFakeTransit(t *testing.T) (*fakeTransit, *httptest.Server) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeTransit{priv: priv, pub: pub, key: "ledger-seal"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeTransit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	tok := r.Header.Get("X-Vault-Token")
	f.lastTok.Store(tok)
	if tok != fakeAuth {
		writeJSON(w, http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"errors": []string{"method"}})
		return
	}
	var in struct{ Input, Signature string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []string{"bad json"}})
		return
	}
	msg, err := base64.StdEncoding.DecodeString(in.Input)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []string{"bad input"}})
		return
	}
	switch r.URL.Path {
	case "/v1/transit/sign/" + f.key:
		sig := ed25519.Sign(f.priv, msg)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
			"signature": FormatSignature(1, sig), "key_version": 1}})
	case "/v1/transit/verify/" + f.key:
		v, raw, err := ParseSignature(in.Signature)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []string{"invalid signature"}})
			return
		}
		if v != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []string{"invalid signature: version is too new"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"valid": ed25519.Verify(f.pub, msg, raw)}})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"errors": []string{"no handler"}})
	}
}

func newTestTransit(t *testing.T, addr string) *Transit {
	t.Helper()
	tr, err := NewTransit(TransitConfig{Addr: addr, Token: fakeAuth, Timeout: 2 * time.Second, AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestSignAndVerify(t *testing.T) {
	f, srv := newFakeTransit(t)
	tr := newTestTransit(t, srv.URL)
	ctx := context.Background()
	digest := bytes.Repeat([]byte{0xab}, 32)

	sig, version, err := tr.Sign(ctx, digest)
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 || !strings.HasPrefix(sig, "vault:v1:") {
		t.Fatalf("sig=%q version=%d", sig, version)
	}
	if got := f.lastTok.Load(); got != fakeAuth {
		t.Fatalf("token header = %v, want the configured token", got)
	}

	ok, err := tr.Verify(ctx, digest, sig)
	if err != nil || !ok {
		t.Fatalf("verify own signature: ok=%v err=%v", ok, err)
	}

	// Negative controls: another digest, and a flipped signature bit.
	other := bytes.Repeat([]byte{0xac}, 32)
	if ok, err := tr.Verify(ctx, other, sig); err != nil || ok {
		t.Fatalf("verify other digest: ok=%v err=%v, want false", ok, err)
	}
	_, raw, _ := ParseSignature(sig)
	raw[0] ^= 1
	if ok, err := tr.Verify(ctx, digest, FormatSignature(1, raw)); err != nil || ok {
		t.Fatalf("verify tampered signature: ok=%v err=%v, want false", ok, err)
	}
}

func TestSignRefusesEmptyDigest(t *testing.T) {
	f, srv := newFakeTransit(t)
	tr := newTestTransit(t, srv.URL)
	if _, _, err := tr.Sign(context.Background(), nil); err == nil {
		t.Fatal("signed an empty digest")
	}
	if f.calls.Load() != 0 {
		t.Fatal("called OpenBao for an empty digest")
	}
}

func TestErrorsNeverContainToken(t *testing.T) {
	// A server that echoes the token back in its error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]any{"errors": []string{
			"permission denied for token " + r.Header.Get("X-Vault-Token")}})
	}))
	t.Cleanup(srv.Close)
	tr := newTestTransit(t, srv.URL)

	_, _, err := tr.Sign(context.Background(), []byte{1})
	var te *TransitError
	if !errors.As(err, &te) || te.Status != http.StatusForbidden || te.Op != "sign" {
		t.Fatalf("got %v, want a 403 TransitError", err)
	}
	if strings.Contains(err.Error(), fakeAuth) {
		t.Fatalf("error leaks the token: %v", err)
	}
	if !strings.Contains(err.Error(), logging.Masked) {
		t.Fatalf("error should show the masked message: %v", err)
	}
	if _, err := tr.Verify(context.Background(), []byte{1}, "vault:v1:AA=="); err == nil || strings.Contains(err.Error(), fakeAuth) {
		t.Fatalf("verify error %v", err)
	}
}

func TestServerErrorsAndBadResponses(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"500 without json": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<html>oops</html>"))
		},
		"200 not json": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not json"))
		},
		"200 bad signature": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"signature": "garbage"}})
		},
		"200 version mismatch": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"signature": "vault:v2:AAAA", "key_version": 3}})
		},
		"503 sealed": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"errors": []string{"Vault is sealed"}})
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			tr := newTestTransit(t, srv.URL)
			if _, _, err := tr.Sign(context.Background(), []byte{1}); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestVerifyWithoutResultIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{}})
	}))
	t.Cleanup(srv.Close)
	ok, err := newTestTransit(t, srv.URL).Verify(context.Background(), []byte{1}, "vault:v1:AA==")
	if err == nil || ok {
		t.Fatalf("ok=%v err=%v: a missing result must not read as valid or invalid", ok, err)
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	tr, err := NewTransit(TransitConfig{Addr: srv.URL, Token: fakeAuth, Timeout: 100 * time.Millisecond, AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _, err = tr.Sign(context.Background(), []byte{1})
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("timeout took %v", d)
	}
	if strings.Contains(err.Error(), fakeAuth) {
		t.Fatalf("error leaks the token: %v", err)
	}
}

func TestContextCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	tr := newTestTransit(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := tr.Verify(ctx, []byte{1}, "vault:v1:AA==")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context.DeadlineExceeded", err)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var leaked atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "" {
			leaked.Store(true)
		}
	}))
	t.Cleanup(elsewhere.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/v1/transit/sign/ledger-seal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	_, _, err := newTestTransit(t, srv.URL).Sign(context.Background(), []byte{1})
	var te *TransitError
	if !errors.As(err, &te) || te.Status != http.StatusTemporaryRedirect {
		t.Fatalf("got %v, want the redirect reported as an error", err)
	}
	if leaked.Load() {
		t.Fatal("token was sent to the redirect target")
	}
}

func TestNewTransitValidates(t *testing.T) {
	ok := TransitConfig{Addr: "https://openbao:8200", Token: fakeAuth}
	if _, err := NewTransit(ok); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	bad := map[string]TransitConfig{
		"plaintext":       {Addr: "http://openbao:8200", Token: fakeAuth},
		"no token":        {Addr: "https://openbao:8200"},
		"blank token":     {Addr: "https://openbao:8200", Token: "  "},
		"bad scheme":      {Addr: "ftp://openbao", Token: fakeAuth},
		"no host":         {Addr: "https://", Token: fakeAuth},
		"userinfo":        {Addr: "https://u:p@openbao", Token: fakeAuth}, //nolint:gosec // a URL with userinfo must be refused
		"query":           {Addr: "https://openbao?x=1", Token: fakeAuth},
		"path in key":     {Addr: "https://openbao", Token: fakeAuth, Key: "../sys/seal"},
		"uppercase key":   {Addr: "https://openbao", Token: fakeAuth, Key: "Ledger"},
		"not a url at al": {Addr: "::::", Token: fakeAuth},
	}
	for name, cfg := range bad {
		_, err := NewTransit(cfg)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), fakeAuth) {
			t.Errorf("%s: error leaks the token: %v", name, err)
		}
	}
	cfg := ok
	cfg.Addr = "http://127.0.0.1:8200"
	cfg.AllowPlaintext = true
	tr, err := NewTransit(cfg)
	if err != nil {
		t.Fatalf("plaintext with AllowPlaintext refused: %v", err)
	}
	if tr.Key() != DefaultKey || tr.signURL != "http://127.0.0.1:8200/v1/transit/sign/ledger-seal" {
		t.Fatalf("key=%q signURL=%q", tr.Key(), tr.signURL)
	}
}

func TestConfigNeverPrintsToken(t *testing.T) {
	cfg := TransitConfig{Addr: "https://openbao:8200", Token: fakeAuth, Key: DefaultKey}
	for _, s := range []string{
		fmt.Sprint(cfg), fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg), cfg.String(),
	} {
		if strings.Contains(s, fakeAuth) {
			t.Fatalf("printed token: %s", s)
		}
	}
	var buf bytes.Buffer
	logging.New(&buf, "ledger", slog.LevelInfo).Info("config", slog.Any("openbao", cfg))
	if strings.Contains(buf.String(), fakeAuth) || !strings.Contains(buf.String(), "openbao:8200") {
		t.Fatalf("log line: %s", buf.String())
	}
}

func TestLoadTransitConfig(t *testing.T) {
	env := map[string]string{ //nolint:gosec // names a file path, holds no credential
		"OPENBAO_ADDR":            "https://openbao:8200",
		"OPENBAO_TOKEN_FILE":      "/run/secrets/openbao_ledger_token",
		"OPENBAO_ALLOW_PLAINTEXT": "true",
	}
	files := map[string]string{"/run/secrets/openbao_ledger_token": fakeAuth + "\n"}
	l := config.NewLoader(func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, errors.New("no such file")
		})
	cfg := LoadTransitConfig(l)
	if err := l.Err(); err != nil {
		t.Fatal(err)
	}
	if cfg.Token != fakeAuth || cfg.Key != DefaultKey || cfg.Timeout != DefaultTimeout || !cfg.AllowPlaintext {
		t.Fatalf("got %s", cfg)
	}

	empty := config.NewLoader(func(string) (string, bool) { return "", false }, nil)
	LoadTransitConfig(empty)
	err := empty.Err()
	if err == nil || !strings.Contains(err.Error(), "OPENBAO_ADDR") || !strings.Contains(err.Error(), "OPENBAO_TOKEN") {
		t.Fatalf("got %v", err)
	}
}

func TestSignatureAndKeyIDForms(t *testing.T) {
	raw := []byte{1, 2, 3, 250}
	v, got, err := ParseSignature(FormatSignature(7, raw))
	if err != nil || v != 7 || !bytes.Equal(got, raw) {
		t.Fatalf("round trip: v=%d got=%v err=%v", v, got, err)
	}
	for _, bad := range []string{"", "vault:v1", "vault:1:AA==", "vault:v0:AA==", "vault:vx:AA==",
		"other:v1:AA==", "vault:v1:!!", "vault:v1:"} {
		if _, _, err := ParseSignature(bad); err == nil {
			t.Errorf("ParseSignature(%q) accepted", bad)
		}
	}

	k, n, err := ParseKeyID(KeyID("ledger-seal", 3))
	if err != nil || k != "ledger-seal" || n != 3 {
		t.Fatalf("key id round trip: %q %d %v", k, n, err)
	}
	for _, bad := range []string{"", "ledger-seal", ":v1", "ledger-seal:v", "ledger-seal:v0", "ledger-seal:vx"} {
		if _, _, err := ParseKeyID(bad); err == nil {
			t.Errorf("ParseKeyID(%q) accepted", bad)
		}
	}
}

func TestNewSealerValidates(t *testing.T) {
	if _, err := NewSealer(nil, DefaultKey, nil); err == nil {
		t.Error("nil signer accepted")
	}
	_, srv := newFakeTransit(t)
	tr := newTestTransit(t, srv.URL)
	if _, err := NewSealer(tr, "bad/key", nil); err == nil {
		t.Error("bad key accepted")
	}
	if _, err := NewSealer(tr, DefaultKey, nil); err != nil {
		t.Errorf("valid sealer refused: %v", err)
	}
}
