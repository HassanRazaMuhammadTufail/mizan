package envelope_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// Same pinned image as compose.yaml.
const openbaoImage = "openbao/openbao:2.7.4@sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908"

var repoRoot = filepath.Join("..", "..", "..")

type tokens struct{ root, ledger, customers string }

// TestEnvelopeAgainstOpenBao runs OpenBao with deploy/openbao's entrypoint,
// init and policies (the files compose uses) and exercises envelope
// encryption, rotation, rewrap, the blind index and the policies with the
// real transit engine.
func TestEnvelopeAgainstOpenBao(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	tok := tokens{root: randomHex(t), ledger: randomHex(t), customers: randomHex(t)}
	addr := startOpenBao(ctx, t, tok)

	tr, err := envelope.NewTransit(envelope.TransitConfig{
		Addr: addr, Token: tok.customers, Timeout: 10 * time.Second, AllowPlaintext: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := envelope.New(tr)
	if err != nil {
		t.Fatal(err)
	}
	rec := envelope.Context{Table: "customers", Column: "emirates_id", RecordID: "4f1c2b7e-0000-4000-8000-000000000001"}
	moved := envelope.Context{Table: "customers", Column: "emirates_id", RecordID: "4f1c2b7e-0000-4000-8000-000000000002"}
	plain := []byte("784199012345671")

	old, err := c.Seal(ctx, rec, plain)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("round trip", func(t *testing.T) {
		got, err := c.Open(ctx, rec, old)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("got %q, %v", got, err)
		}
		if v, err := envelope.KeyVersion(old); err != nil || v != 1 {
			t.Fatalf("KeyVersion = %d, %v; want 1", v, err)
		}
	})

	t.Run("ciphertext moved to another record fails", func(t *testing.T) {
		if _, err := c.Open(ctx, moved, old); !errors.Is(err, envelope.ErrOpen) {
			t.Fatalf("got %v, want ErrOpen", err)
		}
	})

	t.Run("a tampered wrapped key is refused by OpenBao", func(t *testing.T) {
		bad := bytes.Clone(old)
		// The wrapped key starts at offset 3 with "vault:v1:"; change one
		// base64 character of its payload to another valid one.
		i := 3 + len("vault:v1:") + 4
		if bad[i] == 'A' {
			bad[i] = 'B'
		} else {
			bad[i] = 'A'
		}
		_, err := c.Open(ctx, rec, bad)
		var te *envelope.TransitError
		if !errors.Is(err, envelope.ErrOpen) || !errors.As(err, &te) || te.Status != http.StatusBadRequest {
			t.Fatalf("got %v, want ErrOpen from an HTTP 400", err)
		}
	})

	idx1, err := envelope.EmiratesIDIndex(ctx, tr, "784-1990-1234567-1")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("blind index: equal for equal IDs, different for different IDs", func(t *testing.T) {
		for _, form := range []string{"784199012345671", "784 1990 1234567 1", " 784-1990-1234567-1\n"} {
			got, err := envelope.EmiratesIDIndex(ctx, tr, form)
			if err != nil {
				t.Fatal(err)
			}
			if got.KeyVersion != 1 || !bytes.Equal(got.MAC, idx1.MAC) {
				t.Fatalf("%q: index %d:%x, want 1:%x", form, got.KeyVersion, got.MAC, idx1.MAC)
			}
		}
		other, err := envelope.EmiratesIDIndex(ctx, tr, "784-1990-1234568-1")
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(other.MAC, idx1.MAC) {
			t.Fatal("different IDs gave the same index")
		}
	})

	t.Run("rotate: old and new envelopes decrypt, rewrap moves to latest", func(t *testing.T) {
		if code := bao(ctx, t, addr, tok.root, http.MethodPost, "transit/keys/customers-pii/rotate"); code/100 != 2 {
			t.Fatalf("rotate as root: HTTP %d", code)
		}
		cur, err := c.Seal(ctx, rec, plain)
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := envelope.KeyVersion(cur); v != 2 {
			t.Fatalf("new envelope at KEK version %d, want 2", v)
		}
		for name, e := range map[string][]byte{"old": old, "new": cur} {
			got, err := c.Open(ctx, rec, e)
			if err != nil || !bytes.Equal(got, plain) {
				t.Fatalf("%s envelope after rotation: %q, %v", name, got, err)
			}
		}
		re, err := c.Rewrap(ctx, old)
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := envelope.KeyVersion(re); v != 2 {
			t.Fatalf("rewrapped envelope at KEK version %d, want 2", v)
		}
		// Only the wrapped key changed: same nonce and ciphertext (the tail).
		tail := len(old) - (len(plain) + 16 + 12)
		if !bytes.Equal(old[tail:], re[len(re)-(len(old)-tail):]) {
			t.Fatal("rewrap changed the nonce or ciphertext")
		}
		got, err := c.Open(ctx, rec, re)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("rewrapped envelope: %q, %v", got, err)
		}
		if _, err := c.Open(ctx, moved, re); !errors.Is(err, envelope.ErrOpen) {
			t.Fatalf("rewrapped envelope in another record: %v, want ErrOpen", err)
		}
	})

	t.Run("blind index is stable across rotation of the encryption key", func(t *testing.T) {
		got, err := envelope.EmiratesIDIndex(ctx, tr, "784199012345671")
		if err != nil {
			t.Fatal(err)
		}
		if got.KeyVersion != 1 || !bytes.Equal(got.MAC, idx1.MAC) {
			t.Fatal("index changed when customers-pii rotated")
		}
	})

	t.Run("customers token is limited to its four operations", func(t *testing.T) {
		for _, p := range []struct{ method, path string }{
			{http.MethodGet, "transit/keys/customers-pii"},
			{http.MethodGet, "transit/export/encryption-key/customers-pii"},
			{http.MethodGet, "transit/backup/customers-pii"},
			{http.MethodPost, "transit/keys/customers-pii/rotate"},
			{http.MethodPost, "transit/keys/customers-pii/config"},
			{http.MethodDelete, "transit/keys/customers-pii"},
			{http.MethodPost, "transit/encrypt/customers-pii"},
			{http.MethodPost, "transit/datakey/wrapped/customers-pii"},
			{http.MethodGet, "transit/keys/customers-index"},
			{http.MethodGet, "transit/export/hmac-key/customers-index"},
			{http.MethodPost, "transit/keys/customers-index/rotate"},
			{http.MethodPost, "transit/datakey/plaintext/customers-index"},
			{http.MethodPost, "transit/hmac/customers-pii/sha2-256"},
			{http.MethodGet, "transit/keys/ledger-seal"},
			{http.MethodPost, "transit/sign/ledger-seal"},
			{http.MethodPost, "transit/verify/ledger-seal"},
			{http.MethodGet, "sys/mounts"},
			{http.MethodGet, "sys/policies/acl/customers-pii"},
		} {
			if code := bao(ctx, t, addr, tok.customers, p.method, p.path); code != http.StatusForbidden {
				t.Errorf("%s %s with the customers token: HTTP %d, want 403", p.method, p.path, code)
			}
		}
	})

	t.Run("ledger token gets 403 on the customers keys", func(t *testing.T) {
		ledger, err := envelope.NewTransit(envelope.TransitConfig{Addr: addr, Token: tok.ledger, AllowPlaintext: true})
		if err != nil {
			t.Fatal(err)
		}
		lc, err := envelope.New(ledger)
		if err != nil {
			t.Fatal(err)
		}
		is403 := func(name string, err error) {
			t.Helper()
			var te *envelope.TransitError
			if !errors.As(err, &te) || te.Status != http.StatusForbidden || errors.Is(err, envelope.ErrOpen) {
				t.Errorf("%s with the ledger token: %v, want a 403", name, err)
			}
		}
		_, err = lc.Seal(ctx, rec, plain)
		is403("datakey", err)
		_, err = lc.Open(ctx, rec, old)
		is403("decrypt", err)
		_, err = lc.Rewrap(ctx, old)
		is403("rewrap", err)
		_, err = envelope.EmiratesIDIndex(ctx, ledger, "784199012345671")
		is403("hmac", err)
		for _, path := range []string{"transit/keys/customers-pii", "transit/keys/customers-index"} {
			if code := bao(ctx, t, addr, tok.ledger, http.MethodGet, path); code != http.StatusForbidden {
				t.Errorf("GET %s with the ledger token: HTTP %d, want 403", path, code)
			}
		}
	})

	t.Run("keys are not exportable", func(t *testing.T) {
		for _, k := range []string{"customers-pii", "customers-index"} {
			if code := bao(ctx, t, addr, tok.root, http.MethodGet, "transit/export/encryption-key/"+k); code/100 == 2 {
				t.Errorf("root exported %s", k)
			}
		}
	})

	// Last: it changes the index key for good.
	t.Run("rotating the index key changes the index; the old version still matches", func(t *testing.T) {
		if code := bao(ctx, t, addr, tok.root, http.MethodPost, "transit/keys/customers-index/rotate"); code/100 != 2 {
			t.Fatalf("rotate as root: HTTP %d", code)
		}
		cur, err := envelope.EmiratesIDIndex(ctx, tr, "784199012345671")
		if err != nil {
			t.Fatal(err)
		}
		if cur.KeyVersion != 2 || bytes.Equal(cur.MAC, idx1.MAC) {
			t.Fatalf("after rotation: version %d, unchanged %t; want 2, false", cur.KeyVersion, bytes.Equal(cur.MAC, idx1.MAC))
		}
		at1, err := envelope.EmiratesIDIndexAt(ctx, tr, "784199012345671", 1)
		if err != nil {
			t.Fatal(err)
		}
		if at1.KeyVersion != 1 || !bytes.Equal(at1.MAC, idx1.MAC) {
			t.Fatal("index at version 1 no longer matches the stored one")
		}
	})

	t.Run("a wrong token is an error that never contains it", func(t *testing.T) {
		bad, err := envelope.NewTransit(envelope.TransitConfig{Addr: addr, Token: "wrong-" + tok.customers, AllowPlaintext: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = envelope.EmiratesIDIndex(ctx, bad, "784199012345671")
		if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), tok.customers) {
			t.Fatalf("got %v", err)
		}
	})
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// startOpenBao runs OpenBao with deploy/openbao's entrypoint, init and
// policies, the way compose does, and returns its address.
func startOpenBao(ctx context.Context, t *testing.T, tok tokens) string {
	t.Helper()
	dir := filepath.Join(repoRoot, "deploy", "openbao")
	files := []testcontainers.ContainerFile{
		{Reader: strings.NewReader(tok.root + "\n"), ContainerFilePath: "/run/secrets/openbao_root_token", FileMode: 0o600},
		{Reader: strings.NewReader(tok.ledger + "\n"), ContainerFilePath: "/run/secrets/openbao_ledger_token", FileMode: 0o600},
		{Reader: strings.NewReader(tok.customers + "\n"), ContainerFilePath: "/run/secrets/openbao_customers_token", FileMode: 0o600},
	}
	for _, f := range []string{"entrypoint.sh", "init.sh", "ledger-seal-policy.hcl", "customers-pii-policy.hcl"} {
		files = append(files, testcontainers.ContainerFile{
			HostFilePath: filepath.Join(dir, f), ContainerFilePath: "/usr/local/share/openbao/" + f, FileMode: 0o644,
		})
	}
	ctr, err := testcontainers.Run(ctx, openbaoImage,
		testcontainers.WithEntrypoint("/usr/bin/dumb-init", "/bin/sh", "/usr/local/share/openbao/entrypoint.sh"),
		testcontainers.WithConfigModifier(func(c *container.Config) { c.User = "0:0" }),
		testcontainers.WithFiles(files...),
		testcontainers.WithExposedPorts("8200/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("openbao: ready").WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start openbao (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	ep, err := ctr.PortEndpoint(ctx, "8200/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

// bao makes a bare request to OpenBao and returns the HTTP status.
func bao(ctx context.Context, t *testing.T, addr, token, method, path string) int {
	t.Helper()
	var body *strings.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		body = strings.NewReader("")
	} else {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, addr+"/v1/"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}
