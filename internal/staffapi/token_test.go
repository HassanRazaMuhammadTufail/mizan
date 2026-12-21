package staffapi_test

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/staffapi"
)

const (
	testIssuer   = "https://localhost:8543/realms/mizan-staff"
	testAudience = "mizan-staff-api"
)

var (
	keysOnce          sync.Once
	issuerKey, rogueK *rsa.PrivateKey
)

// keys returns the test issuer's key and an unrelated one, made once.
func keys(t testing.TB) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keysOnce.Do(func() {
		var err error
		if issuerKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
		if rogueK, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return issuerKey, rogueK
}

// testNow is the fixed clock tokens are judged against.
var testNow = time.Unix(1_800_000_000, 0)

// claims is a Keycloak-shaped access token payload for the test issuer.
func claims(sub string, roles ...string) map[string]any {
	return map[string]any{
		"iss": testIssuer, "aud": []string{testAudience, "account"}, "sub": sub, "typ": "Bearer",
		"azp": "mizan-console", "iat": testNow.Unix() - 10, "exp": testNow.Unix() + 290,
		"realm_access": map[string]any{"roles": roles},
	}
}

func enc(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// sign makes an RS256 compact JWS of payload with key.
func sign(key *rsa.PrivateKey, hdr map[string]any, payload map[string]any) string {
	in := enc(hdr) + "." + enc(payload)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, d[:])
	if err != nil {
		panic(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func mint(t testing.TB, payload map[string]any) string {
	k, _ := keys(t)
	return sign(k, map[string]any{"alg": "RS256", "typ": "JWT", "kid": "test"}, payload)
}

func verifier(t testing.TB) *staffapi.Verifier {
	k, _ := keys(t)
	return &staffapi.Verifier{Key: &k.PublicKey, Issuer: testIssuer, Audience: testAudience, Now: func() time.Time { return testNow }}
}

func TestVerifyAcceptsAKeycloakAccessToken(t *testing.T) {
	c, err := verifier(t).Verify(mint(t, claims("0198b000-0000-7000-8000-000000000001", "analyst", "default-roles-mizan-staff")))
	if err != nil {
		t.Fatal(err)
	}
	if c.Subject != "0198b000-0000-7000-8000-000000000001" || len(c.Roles) != 2 || c.ClientID != "mizan-console" {
		t.Fatalf("claims = %+v", c)
	}
	// aud as a single string is also how Keycloak may send it.
	p := claims("u1", "analyst")
	p["aud"] = testAudience
	if _, err := verifier(t).Verify(mint(t, p)); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	k, rogue := keys(t)
	with := func(f func(map[string]any)) map[string]any {
		p := claims("u1", "supervisor")
		f(p)
		return p
	}
	good := mint(t, claims("u1", "supervisor"))
	parts := strings.Split(good, ".")
	pub, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})
	hsIn := enc(map[string]any{"alg": "HS256", "typ": "JWT"}) + "." + parts[1]
	mac := hmac.New(sha256.New, pubPEM)
	mac.Write([]byte(hsIn))

	cases := map[string]struct {
		token  string
		reason string
	}{
		"expired":                             {mint(t, with(func(p map[string]any) { p["iat"], p["exp"] = testNow.Unix()-400, testNow.Unix()-100 })), "expired"},
		"forged (other key)":                  {sign(rogue, map[string]any{"alg": "RS256"}, claims("u1", "supervisor")), "signature"},
		"wrong audience":                      {mint(t, with(func(p map[string]any) { p["aud"] = []string{"account"} })), "audience"},
		"no audience":                         {mint(t, with(func(p map[string]any) { delete(p, "aud") })), "audience"},
		"wrong issuer":                        {mint(t, with(func(p map[string]any) { p["iss"] = "https://evil.example/realms/mizan-staff" })), "issuer"},
		"customer issuer":                     {mint(t, with(func(p map[string]any) { p["iss"] = "mizan-customer-idp-demo" })), "issuer"},
		"long-lived":                          {mint(t, with(func(p map[string]any) { p["iat"], p["exp"] = testNow.Unix()-10, testNow.Unix()+3600 })), "lifetime"},
		"just over 5 min":                     {mint(t, with(func(p map[string]any) { p["iat"], p["exp"] = testNow.Unix()-10, testNow.Unix()+291 })), "lifetime"},
		"no exp":                              {mint(t, with(func(p map[string]any) { delete(p, "exp") })), "exp missing"},
		"no iat":                              {mint(t, with(func(p map[string]any) { delete(p, "iat") })), "iat missing"},
		"issued in future":                    {mint(t, with(func(p map[string]any) { p["iat"], p["exp"] = testNow.Unix()+120, testNow.Unix()+300 })), "issued in the future"},
		"not before":                          {mint(t, with(func(p map[string]any) { p["nbf"] = testNow.Unix() + 120 })), "not yet valid"},
		"id token":                            {mint(t, with(func(p map[string]any) { p["typ"] = "ID" })), "not an access token"},
		"refresh token":                       {mint(t, with(func(p map[string]any) { p["typ"] = "Refresh" })), "not an access token"},
		"bad subject":                         {mint(t, with(func(p map[string]any) { p["sub"] = "u1:admin" })), "subject"},
		"alg none":                            {enc(map[string]any{"alg": "none"}) + "." + parts[1] + ".", "alg"},
		"HS256 with the public key as secret": {hsIn + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), "alg"},
		"header jwk":                          {sign(rogue, map[string]any{"alg": "RS256", "jwk": map[string]any{"kty": "RSA"}}, claims("u1", "supervisor")), "header names keys or extensions"},
		"tampered payload": {parts[0] + "." + enc(with(func(p map[string]any) {
			p["realm_access"] = map[string]any{"roles": []string{"supervisor", "compliance-officer"}}
		})) + "." + parts[2], "signature"},
		"padded base64": {parts[0] + "=." + parts[1] + "." + parts[2], "header encoding"},
		"two parts":     {parts[0] + "." + parts[1], "not a compact JWS"},
		"empty":         {"", "size"},
		"huge":          {strings.Repeat("a", 9000), "size"},
	}
	v := verifier(t)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(tc.token)
			if !errors.Is(err, staffapi.ErrBadToken) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if got := staffapi.RefusalReason(err); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

func TestVerifyLeewayAtExpiry(t *testing.T) {
	v := verifier(t)
	p := claims("u1", "analyst")
	p["iat"], p["exp"] = testNow.Unix()-280, testNow.Unix()-20 // expired 20 s ago, within the 30 s leeway
	if _, err := v.Verify(mint(t, p)); err != nil {
		t.Fatalf("within leeway: %v", err)
	}
	p["iat"], p["exp"] = testNow.Unix()-300, testNow.Unix()-30
	if _, err := v.Verify(mint(t, p)); staffapi.RefusalReason(err) != "expired" {
		t.Fatalf("at the leeway: %v", err)
	}
}

func TestParseRSAPublicKey(t *testing.T) {
	k, _ := keys(t)
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := staffapi.ParseRSAPublicKey(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})); err != nil {
		t.Fatal(err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // G403: the test is that a short key is refused
	if err != nil {
		t.Fatal(err)
	}
	der, _ = x509.MarshalPKIXPublicKey(&small.PublicKey)
	if _, err := staffapi.ParseRSAPublicKey(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})); err == nil {
		t.Fatal("accepted a 1024-bit key")
	}
	if _, err := staffapi.ParseRSAPublicKey([]byte("not pem")); err == nil {
		t.Fatal("accepted garbage")
	}
}
