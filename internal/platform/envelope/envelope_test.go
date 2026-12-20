package envelope

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

// The token the fake OpenBao accepts. Not a real credential.
const fakeAuth = "fake-openbao-auth-5ecr3t"

// A well-formed Emirates ID number for tests; not a real person's.
const testID = "784-1990-1234567-1"

// fakeTransit imitates OpenBao's transit datakey, decrypt, rewrap and hmac
// endpoints for one encryption key and one HMAC key, with rotation.
type fakeTransit struct {
	mu     sync.Mutex
	kek    map[int][]byte
	hmacK  map[int][]byte
	bodies [][]byte // every request body seen
}

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func newFake(t *testing.T) (*fakeTransit, *httptest.Server) {
	t.Helper()
	f := &fakeTransit{kek: map[int][]byte{}, hmacK: map[int][]byte{}}
	f.kek[1] = randBytes(t, 32)
	f.hmacK[1] = randBytes(t, 32)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeTransit) rotatePII(t *testing.T) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kek[len(f.kek)+1] = randBytes(t, 32)
}

func (f *fakeTransit) rotateIndex(t *testing.T) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hmacK[len(f.hmacK)+1] = randBytes(t, 32)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"errors": []string{msg}})
}

func (f *fakeTransit) wrap(v int, dek []byte) string {
	g, _ := cipher.NewGCM(must(aes.NewCipher(f.kek[v])))
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	return "vault:v" + strconv.Itoa(v) + ":" + base64.StdEncoding.EncodeToString(g.Seal(nonce, nonce, dek, nil))
}

func (f *fakeTransit) unwrap(s string) ([]byte, bool) {
	v, err := parseVaultValue(s)
	if err != nil || f.kek[v.version] == nil || len(v.data) < 12 {
		return nil, false
	}
	g, _ := cipher.NewGCM(must(aes.NewCipher(f.kek[v.version])))
	dek, err := g.Open(nil, v.data[:12], v.data[12:], nil)
	return dek, err == nil
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func (f *fakeTransit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("X-Vault-Token") != fakeAuth {
		fail(w, http.StatusForbidden, "permission denied")
		return
	}
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method")
		return
	}
	var body bytes.Buffer
	_, _ = body.ReadFrom(r.Body)
	f.bodies = append(f.bodies, body.Bytes())
	var in struct {
		Bits       int    `json:"bits"`
		Ciphertext string `json:"ciphertext"`
		Input      string `json:"input"`
		KeyVersion int    `json:"key_version"`
	}
	if err := json.Unmarshal(body.Bytes(), &in); err != nil {
		fail(w, http.StatusBadRequest, "bad json")
		return
	}
	latest := len(f.kek)
	switch r.URL.Path {
	case "/v1/transit/datakey/plaintext/customers-pii":
		if in.Bits != 256 {
			fail(w, http.StatusBadRequest, "bits")
			return
		}
		dek := make([]byte, 32)
		_, _ = rand.Read(dek)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
			"plaintext": base64.StdEncoding.EncodeToString(dek), "ciphertext": f.wrap(latest, dek), "key_version": latest}})
	case "/v1/transit/decrypt/customers-pii":
		dek, ok := f.unwrap(in.Ciphertext)
		if !ok {
			fail(w, http.StatusBadRequest, "cipher: message authentication failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"plaintext": base64.StdEncoding.EncodeToString(dek)}})
	case "/v1/transit/rewrap/customers-pii":
		dek, ok := f.unwrap(in.Ciphertext)
		if !ok {
			fail(w, http.StatusBadRequest, "cipher: message authentication failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"ciphertext": f.wrap(latest, dek), "key_version": latest}})
	case "/v1/transit/hmac/customers-index/sha2-256":
		v := in.KeyVersion
		if v == 0 {
			v = len(f.hmacK)
		}
		key := f.hmacK[v]
		msg, err := base64.StdEncoding.DecodeString(in.Input)
		if key == nil || err != nil {
			fail(w, http.StatusBadRequest, "invalid key version or input")
			return
		}
		m := hmac.New(sha256.New, key)
		m.Write(msg)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
			"hmac": "vault:v" + strconv.Itoa(v) + ":" + base64.StdEncoding.EncodeToString(m.Sum(nil))}})
	default:
		fail(w, http.StatusNotFound, "no handler for route")
	}
}

func newTestTransit(t *testing.T, addr string) *Transit {
	t.Helper()
	tr, err := NewTransit(TransitConfig{Addr: addr, Token: fakeAuth, AllowPlaintext: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func newTestCipher(t *testing.T) (*fakeTransit, *Transit, *Cipher) {
	t.Helper()
	f, srv := newFake(t)
	tr := newTestTransit(t, srv.URL)
	c, err := New(tr)
	if err != nil {
		t.Fatal(err)
	}
	return f, tr, c
}

var rec = Context{Table: "customers", Column: "emirates_id", RecordID: "0b9e3c1e-3f43-4d4e-9b52-2b8f0a3e7a11"}

func TestSealOpenRoundTrip(t *testing.T) {
	ctx := context.Background()
	f, _, c := newTestCipher(t)
	plain := []byte("784199012345671")

	e1, err := c.Seal(ctx, rec, plain)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := c.Seal(ctx, rec, plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(e1, e2) {
		t.Fatal("two envelopes of the same value are equal; want a fresh data key and nonce each")
	}
	if e1[0] != Version {
		t.Fatalf("version byte %d, want %d", e1[0], Version)
	}
	if bytes.Contains(e1, plain) {
		t.Fatal("envelope contains the plaintext")
	}
	for _, e := range [][]byte{e1, e2} {
		got, err := c.Open(ctx, rec, e)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("got %q", got)
		}
	}
	if v, err := KeyVersion(e1); err != nil || v != 1 {
		t.Fatalf("KeyVersion = %d, %v; want 1", v, err)
	}
	// Encryption is local: the value never travels to OpenBao.
	for _, b := range f.bodies {
		if bytes.Contains(b, plain) || bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(plain))) {
			t.Fatalf("a request to OpenBao carried the plaintext: %s", b)
		}
	}
}

func TestOpenFailsInAnotherContext(t *testing.T) {
	ctx := context.Background()
	_, _, c := newTestCipher(t)
	env, err := c.Seal(ctx, rec, []byte("784199012345671"))
	if err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string]Context{
		"another record": {Table: rec.Table, Column: rec.Column, RecordID: "another-id"},
		"another column": {Table: rec.Table, Column: "passport_no", RecordID: rec.RecordID},
		"another table":  {Table: "staff", Column: rec.Column, RecordID: rec.RecordID},
		// Length prefixes keep field boundaries: moving bytes from one field
		// to the next is another context.
		"shifted boundary": {Table: rec.Table + "e", Column: "mirates_id", RecordID: rec.RecordID},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := c.Open(ctx, other, env); !errors.Is(err, ErrOpen) {
				t.Fatalf("got %v, want ErrOpen", err)
			}
		})
	}
}

// layout returns the offsets of the wrapped key, nonce and ciphertext.
func layout(env []byte) (wStart, wEnd, nEnd int) {
	n := int(binary.BigEndian.Uint16(env[1:3]))
	return 3, 3 + n, 3 + n + 12
}

func flip(env []byte, i int) []byte {
	out := bytes.Clone(env)
	out[i] ^= 0x01
	return out
}

func withWrapped(env []byte, wrapped string) []byte {
	_, we, _ := layout(env)
	out := binary.BigEndian.AppendUint16([]byte{env[0]}, uint16(len(wrapped))) //nolint:gosec // short test strings
	out = append(out, wrapped...)
	return append(out, env[we:]...)
}

func TestOpenRefusesTamperedEnvelopes(t *testing.T) {
	ctx := context.Background()
	_, _, c := newTestCipher(t)
	env, err := c.Seal(ctx, rec, []byte("784199012345671"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.Seal(ctx, rec, []byte("784199012345671"))
	if err != nil {
		t.Fatal(err)
	}
	ws, we, ne := layout(env)
	wrapped := string(env[ws:we])
	wv, err := parseVaultValue(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	// Flip a bit inside the wrapped key's decoded bytes, keeping its form.
	tamperedKey := bytes.Clone(wv.data)
	tamperedKey[len(tamperedKey)-1] ^= 0x01
	_, owe, _ := layout(other)

	cases := map[string][]byte{
		"version byte 0":          append([]byte{0}, env[1:]...),
		"version byte 2":          append([]byte{2}, env[1:]...),
		"wrapped key bytes":       withWrapped(env, "vault:v1:"+base64.StdEncoding.EncodeToString(tamperedKey)),
		"wrapped key version":     withWrapped(env, "vault:v7:"+base64.StdEncoding.EncodeToString(wv.data)),
		"wrapped key not vault":   withWrapped(env, "xault"+wrapped[5:]),
		"wrapped key of another":  withWrapped(env, string(other[3:owe])),
		"wrapped key length":      flip(env, 2),
		"nonce":                   flip(env, we),
		"ciphertext":              flip(env, ne),
		"tag":                     flip(env, len(env)-1),
		"truncated":               env[:len(env)-1],
		"truncated to the header": env[:ne],
		"empty":                   nil,
		"trailing byte":           append(bytes.Clone(env), 0),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := c.Open(ctx, rec, bad)
			if !errors.Is(err, ErrOpen) {
				t.Fatalf("got %v, want ErrOpen", err)
			}
			if got != nil {
				t.Fatal("returned plaintext with an error")
			}
		})
	}
	// The original still opens.
	if _, err := c.Open(ctx, rec, env); err != nil {
		t.Fatal(err)
	}
}

func TestRotationAndRewrap(t *testing.T) {
	ctx := context.Background()
	f, _, c := newTestCipher(t)
	plain := []byte("784199012345671")
	old, err := c.Seal(ctx, rec, plain)
	if err != nil {
		t.Fatal(err)
	}
	f.rotatePII(t)
	cur, err := c.Seal(ctx, rec, plain)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := KeyVersion(old); v != 1 {
		t.Fatalf("old envelope at version %d, want 1", v)
	}
	if v, _ := KeyVersion(cur); v != 2 {
		t.Fatalf("new envelope at version %d, want 2", v)
	}
	for _, e := range [][]byte{old, cur} {
		if got, err := c.Open(ctx, rec, e); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("open after rotation: %q, %v", got, err)
		}
	}
	re, err := c.Rewrap(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := KeyVersion(re); v != 2 {
		t.Fatalf("rewrapped envelope at version %d, want 2", v)
	}
	_, owe, one := layout(old)
	_, rwe, rne := layout(re)
	if !bytes.Equal(old[owe:one], re[rwe:rne]) || !bytes.Equal(old[one:], re[rne:]) {
		t.Fatal("rewrap changed the nonce or ciphertext")
	}
	if got, err := c.Open(ctx, rec, re); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open rewrapped: %q, %v", got, err)
	}
	if _, err := c.Rewrap(ctx, append([]byte{9}, old[1:]...)); !errors.Is(err, ErrOpen) {
		t.Fatalf("rewrap of a bad envelope: %v, want ErrOpen", err)
	}
}

func TestSealValidates(t *testing.T) {
	ctx := context.Background()
	_, _, c := newTestCipher(t)
	long := strings.Repeat("x", 256)
	for name, cx := range map[string]Context{
		"no table":       {Column: "c", RecordID: "r"},
		"no column":      {Table: "t", RecordID: "r"},
		"no record":      {Table: "t", Column: "c"},
		"long record id": {Table: "t", Column: "c", RecordID: long},
	} {
		if _, err := c.Seal(ctx, cx, []byte("x")); err == nil {
			t.Errorf("%s: sealed", name)
		}
		if _, err := c.Open(ctx, cx, []byte("x")); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	if _, err := c.Seal(ctx, rec, nil); err == nil {
		t.Error("sealed an empty value")
	}
	if _, err := c.Seal(ctx, rec, make([]byte, maxPlaintext+1)); err == nil {
		t.Error("sealed an oversized value")
	}
	if _, err := New(nil); err == nil {
		t.Error("New(nil) succeeded")
	}
}

func TestKeyServiceFailureIsNotErrOpen(t *testing.T) {
	ctx := context.Background()
	_, srv := newFake(t)
	c := must(New(newTestTransit(t, srv.URL)))
	env, err := c.Seal(ctx, rec, []byte("784199012345671"))
	if err != nil {
		t.Fatal(err)
	}
	wrongTok := must(NewTransit(TransitConfig{Addr: srv.URL, Token: "not-the-token", AllowPlaintext: true}))
	_, err = must(New(wrongTok)).Open(ctx, rec, env)
	var te *TransitError
	if !errors.As(err, &te) || te.Status != http.StatusForbidden || errors.Is(err, ErrOpen) {
		t.Fatalf("got %v, want a 403 TransitError that is not ErrOpen", err)
	}
}

// A malicious or broken key service must not get a short key accepted.
func TestBadDataKeysAreRefused(t *testing.T) {
	for name, resp := range map[string]string{
		"16-byte key":    `{"data":{"plaintext":"` + base64.StdEncoding.EncodeToString(make([]byte, 16)) + `","ciphertext":"vault:v1:AAAA"}}`,
		"no key":         `{"data":{"ciphertext":"vault:v1:AAAA"}}`,
		"key not string": `{"data":{"plaintext":12,"ciphertext":"vault:v1:AAAA"}}`,
		"bad wrapped":    `{"data":{"plaintext":"` + base64.StdEncoding.EncodeToString(make([]byte, 32)) + `","ciphertext":"nope"}}`,
		"not json":       `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(resp))
			}))
			defer srv.Close()
			if _, err := must(New(newTestTransit(t, srv.URL))).Seal(context.Background(), rec, []byte("x")); err == nil {
				t.Fatal("sealed with a bad data key")
			}
		})
	}
}

func TestErrorsNeverContainToken(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A server that echoes the token back in its error.
		fail(w, http.StatusInternalServerError, "bad token "+r.Header.Get("X-Vault-Token")+" "+strings.Repeat("x", 300))
	}))
	tr := newTestTransit(t, srv.URL)
	c := must(New(tr))
	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		if strings.Contains(err.Error(), fakeAuth) || strings.Contains(fmt.Sprintf("%+v %#v", err, err), fakeAuth) {
			t.Fatalf("%s: error contains the token: %v", name, err)
		}
	}
	env := append([]byte{Version, 0, 13}, "vault:v1:AAAA"...)
	env = append(env, make([]byte, 28)...)
	_, err := c.Seal(ctx, rec, []byte("x"))
	check("seal", err)
	var te *TransitError
	if !errors.As(err, &te) || te.Status != 500 || !strings.Contains(err.Error(), logging.Masked) {
		t.Fatalf("got %v, want a 500 with the token masked", err)
	}
	_, err = c.Open(ctx, rec, env)
	check("open", err)
	_, err = c.Rewrap(ctx, env)
	check("rewrap", err)
	_, err = EmiratesIDIndex(ctx, tr, testID)
	check("hmac", err)

	// Unreachable server: the transport error names the URL, not the token.
	srv.Close()
	_, err = c.Seal(ctx, rec, []byte("x"))
	check("unreachable", err)
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var leaked sync.Map
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked.Store("token", r.Header.Get("X-Vault-Token"))
	}))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // the redirect is the test
	}))
	defer srv.Close()
	tr := newTestTransit(t, srv.URL)
	_, _, err := tr.DataKey(context.Background())
	var te *TransitError
	if !errors.As(err, &te) || te.Status != http.StatusTemporaryRedirect {
		t.Fatalf("got %v, want the redirect reported as an error", err)
	}
	if _, ok := leaked.Load("token"); ok {
		t.Fatal("request was sent to the redirect target")
	}
}

func TestTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	tr := must(NewTransit(TransitConfig{Addr: srv.URL, Token: fakeAuth, AllowPlaintext: true, Timeout: 50 * time.Millisecond}))
	start := time.Now()
	if _, _, err := tr.DataKey(context.Background()); err == nil {
		t.Fatal("no error from a server that never answers")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout not applied")
	}
}

func TestNewTransitValidates(t *testing.T) {
	ok := TransitConfig{Addr: "https://openbao:8200", Token: fakeAuth}
	if _, err := NewTransit(ok); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*TransitConfig){
		"empty token":       func(c *TransitConfig) { c.Token = " " },
		"plain http":        func(c *TransitConfig) { c.Addr = "http://openbao:8200" },
		"other scheme":      func(c *TransitConfig) { c.Addr = "ftp://openbao" },
		"no host":           func(c *TransitConfig) { c.Addr = "https://" },
		"userinfo":          func(c *TransitConfig) { c.Addr = "https://u:p@openbao:8200" },
		"query":             func(c *TransitConfig) { c.Addr = "https://openbao:8200?x=1" },
		"bad pii key":       func(c *TransitConfig) { c.PIIKey = "../sys" },
		"bad index key":     func(c *TransitConfig) { c.IndexKey = "a/b" },
		"same keys":         func(c *TransitConfig) { c.IndexKey = DefaultPIIKey },
		"uppercase pii key": func(c *TransitConfig) { c.PIIKey = "PII" },
	} {
		c := ok
		mod(&c)
		if _, err := NewTransit(c); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), fakeAuth) {
			t.Errorf("%s: error contains the token", name)
		}
	}
	plain := ok
	plain.Addr, plain.AllowPlaintext = "http://127.0.0.1:8200", true
	if _, err := NewTransit(plain); err != nil {
		t.Fatalf("plaintext allowed explicitly: %v", err)
	}
}

func TestConfigNeverPrintsToken(t *testing.T) {
	c := TransitConfig{Addr: "https://openbao:8200", Token: fakeAuth}
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("cfg", "transit", c)
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v %+v %#v %s", c, c, c, c), logs.String()} {
		if strings.Contains(s, fakeAuth) {
			t.Fatalf("token printed: %s", s)
		}
	}
}

func TestLoadTransitConfig(t *testing.T) {
	env := map[string]string{ //nolint:gosec // a file path, not a credential
		"OPENBAO_ADDR":       "https://openbao:8200",
		"OPENBAO_TOKEN_FILE": "/run/secrets/openbao_customers_token",
		"OPENBAO_TIMEOUT":    "2s",
	}
	l := config.NewLoader(func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		func(string) ([]byte, error) { return []byte(fakeAuth + "\n"), nil })
	c := LoadTransitConfig(l)
	if err := l.Err(); err != nil {
		t.Fatal(err)
	}
	if c.Token != fakeAuth || c.PIIKey != DefaultPIIKey || c.IndexKey != DefaultIndexKey ||
		c.Timeout != 2*time.Second || c.AllowPlaintext {
		t.Fatalf("got %v", c)
	}
	l = config.NewLoader(func(string) (string, bool) { return "", false }, nil)
	LoadTransitConfig(l)
	if err := l.Err(); err == nil || !strings.Contains(err.Error(), "OPENBAO_ADDR") || !strings.Contains(err.Error(), "OPENBAO_TOKEN") {
		t.Fatalf("got %v, want OPENBAO_ADDR and OPENBAO_TOKEN missing", err)
	}
}

func TestNormaliseEmiratesID(t *testing.T) {
	const want = "784199012345671"
	for _, in := range []string{
		"784-1990-1234567-1",
		"784199012345671",
		"784 1990 1234567 1",
		"  784-1990-1234567-1\n",
		"\t784199012345671 ",
	} {
		got, err := NormaliseEmiratesID(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"",
		"784",
		"78419901234567",                    // 14 digits
		"7841990123456712",                  // 16 digits
		"785-1990-1234567-1",                // not 784
		"123199012345671",                   // not 784
		"784-1990-1234567 1",                // mixed separators
		"784-19901-234567-1",                // separator in the wrong place
		"7841-990-1234567-1",                // separator in the wrong place
		"784--1990-1234567-1",               // double separator
		"784_1990_1234567_1",                // other separator
		"784-1990-123456A-1",                // letter
		"784-1990-1234567-X",                // letter check digit
		"７８４199012345671",                   // full-width digits
		"784-1990-1234567-1-",               // trailing separator
		"784.1990.1234567.1",                // dots
		"784-1990-1234567-12",               // extra digit
		"784\u00a01990\u00a01234567\u00a01", // non-breaking spaces
	} {
		got, err := NormaliseEmiratesID(in)
		if !errors.Is(err, ErrEmiratesID) || got != "" {
			t.Errorf("%q: got %q, %v; want ErrEmiratesID", in, got, err)
			continue
		}
		// The fixed message, so the input is never repeated.
		if err.Error() != ErrEmiratesID.Error() {
			t.Errorf("%q: error %q is not the fixed message", in, err)
		}
	}
}

func TestBlindIndex(t *testing.T) {
	ctx := context.Background()
	f, tr, _ := newTestCipher(t)
	a := must(EmiratesIDIndex(ctx, tr, "784-1990-1234567-1"))
	b := must(EmiratesIDIndex(ctx, tr, " 784199012345671 "))
	c := must(EmiratesIDIndex(ctx, tr, "784 1990 1234567 1"))
	if a.KeyVersion != 1 || len(a.MAC) != 32 || !bytes.Equal(a.MAC, b.MAC) || !bytes.Equal(a.MAC, c.MAC) {
		t.Fatalf("equal IDs in different formats gave %x / %x / %x", a.MAC, b.MAC, c.MAC)
	}
	d := must(EmiratesIDIndex(ctx, tr, "784-1990-1234567-2"))
	if bytes.Equal(a.MAC, d.MAC) {
		t.Fatal("different IDs gave the same index")
	}
	if _, err := EmiratesIDIndex(ctx, tr, "785-1990-1234567-1"); !errors.Is(err, ErrEmiratesID) {
		t.Fatalf("invalid ID: %v", err)
	}
	// The index is not a bare HMAC of the digits: it is domain-separated.
	m := hmac.New(sha256.New, f.hmacK[1])
	m.Write([]byte("784199012345671"))
	if bytes.Equal(m.Sum(nil), a.MAC) {
		t.Fatal("index has no domain label")
	}

	// Rotating the encryption key leaves the index alone.
	f.rotatePII(t)
	if e := must(EmiratesIDIndex(ctx, tr, testID)); e.KeyVersion != 1 || !bytes.Equal(e.MAC, a.MAC) {
		t.Fatal("index changed when the encryption key rotated")
	}
	// Rotating the index key changes it; the old version still computes the
	// old index, which is what the migration relies on.
	f.rotateIndex(t)
	n := must(EmiratesIDIndex(ctx, tr, testID))
	if n.KeyVersion != 2 || bytes.Equal(n.MAC, a.MAC) {
		t.Fatalf("after index rotation: version %d, same MAC %t; want 2, false", n.KeyVersion, bytes.Equal(n.MAC, a.MAC))
	}
	o := must(EmiratesIDIndexAt(ctx, tr, testID, 1))
	if o.KeyVersion != 1 || !bytes.Equal(o.MAC, a.MAC) {
		t.Fatal("index at version 1 differs from the original")
	}
	if _, err := EmiratesIDIndex(ctx, nil, testID); err == nil {
		t.Fatal("nil hasher accepted")
	}
}
