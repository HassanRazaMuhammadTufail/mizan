package usertoken_test

import (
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
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
)

const (
	iss = "mizan-customer-idp-demo"
	aud = "mizan-customer-api"
)

var now = time.Unix(1_800_000_000, 0)

func verifier(t *testing.T, idp *usertokentest.Issuer) *usertoken.Verifier {
	t.Helper()
	return &usertoken.Verifier{Key: idp.PublicKey(), Issuer: iss, Audience: aud, Now: func() time.Time { return now }}
}

func claims(sub string) map[string]any {
	return map[string]any{"iss": iss, "aud": aud, "sub": sub, "iat": now.Unix() - 10, "exp": now.Unix() + 290}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestVerifyGoodToken(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	c, err := verifier(t, idp).Verify(idp.Sign(t, claims("login-0001")))
	if err != nil || c.Subject != "login-0001" {
		t.Fatalf("claims = %+v, err = %v", c, err)
	}
	// The demo identity provider's own shape (deploy/kong/customer-token.sh).
	tok := idp.Token(t, "login-0002", iss, time.Now(), 5*time.Minute)
	v := &usertoken.Verifier{Key: idp.PublicKey(), Issuer: iss, Audience: usertokentest.Audience}
	if c, err := v.Verify(tok); err != nil || c.Subject != "login-0002" {
		t.Fatalf("customer-token.sh shape: %+v, %v", c, err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	other := usertokentest.NewIssuer(t)
	with := func(k string, v any) map[string]any {
		c := claims("login-0001")
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	pubDER, err := x509.MarshalPKIXPublicKey(idp.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	payload := b64(mustJSON(t, claims("login-0001")))
	hsHead := b64([]byte(`{"alg":"HS256","typ":"JWT"}`))
	mac := hmac.New(sha256.New, pubPEM)
	mac.Write([]byte(hsHead + "." + payload))
	good := idp.Sign(t, claims("login-0001"))
	parts := strings.Split(good, ".")

	cases := map[string]struct {
		token  string
		reason string
	}{
		"expired":                             {idp.Sign(t, with("exp", now.Unix()-60)), "expired"},
		"no exp":                              {idp.Sign(t, with("exp", nil)), "exp missing"},
		"no iat":                              {idp.Sign(t, with("iat", nil)), "iat missing"},
		"issued in the future":                {idp.Sign(t, with("iat", now.Unix()+600)), "issued in the future"},
		"lives too long":                      {idp.Sign(t, with("exp", now.Unix()+3600)), "lifetime"},
		"not yet valid":                       {idp.Sign(t, with("nbf", now.Unix()+600)), "not yet valid"},
		"wrong key":                           {other.Sign(t, claims("login-0001")), "signature"},
		"wrong issuer":                        {idp.Sign(t, with("iss", "someone-else")), "issuer"},
		"bad subject":                         {idp.Sign(t, with("sub", "a b")), "subject"},
		"no subject":                          {idp.Sign(t, with("sub", nil)), "subject"},
		"alg none":                            {b64([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + payload + ".", "alg"},
		"HS256 with the public key as secret": {hsHead + "." + payload + "." + b64(mac.Sum(nil)), "alg"},
		"header names a key":                  {b64([]byte(`{"alg":"RS256","jwk":{"kty":"RSA"}}`)) + "." + parts[1] + "." + parts[2], "header names keys or extensions"},
		"payload changed":                     {parts[0] + "." + b64(mustJSON(t, claims("login-0002"))) + "." + parts[2], "signature"},
		"not a JWS":                           {"abc.def", "not a compact JWS"},
		"empty":                               {"", "size"},
		"huge":                                {strings.Repeat("a", 9000), "size"},
	}
	v := verifier(t, idp)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(tc.token)
			if !errors.Is(err, usertoken.ErrBadToken) || usertoken.RefusalReason(err) != tc.reason {
				t.Fatalf("err = %v, reason %q, want %q", err, usertoken.RefusalReason(err), tc.reason)
			}
		})
	}
}

func TestVerifyLeeway(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	v := verifier(t, idp)
	c := claims("login-0001")
	c["iat"] = now.Unix() - 100
	c["exp"] = now.Unix() - 10 // inside the default 30s leeway
	if _, err := v.Verify(idp.Sign(t, c)); err != nil {
		t.Fatalf("10s past exp, within leeway: %v", err)
	}
	c["exp"] = now.Unix() - 31
	if _, err := v.Verify(idp.Sign(t, c)); usertoken.RefusalReason(err) != "expired" {
		t.Fatalf("31s past exp: %v", err)
	}
}

func TestVerifyAudience(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	v := verifier(t, idp)
	for _, aud := range []any{"mizan-customer-api", []string{"other", "mizan-customer-api"}} {
		c := claims("login-0001")
		c["aud"] = aud
		if _, err := v.Verify(idp.Sign(t, c)); err != nil {
			t.Fatalf("aud %v: %v", aud, err)
		}
	}
	for _, aud := range []any{nil, "other", []string{"other"}, 7} {
		c := claims("login-0001")
		delete(c, "aud")
		if aud != nil {
			c["aud"] = aud
		}
		if _, err := v.Verify(idp.Sign(t, c)); usertoken.RefusalReason(err) != "audience" {
			t.Fatalf("aud %v: %v", aud, err)
		}
	}
}

func TestVerifierNotConfigured(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	tok := idp.Sign(t, claims("login-0001"))
	for name, v := range map[string]*usertoken.Verifier{
		"nil":         nil,
		"no key":      {Issuer: iss, Audience: aud},
		"no issuer":   {Key: idp.PublicKey(), Audience: aud},
		"no audience": {Key: idp.PublicKey(), Issuer: iss},
	} {
		if _, err := v.Verify(tok); usertoken.RefusalReason(err) != "verifier not configured" {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestCustomerActor(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	v := verifier(t, idp)
	tok := idp.Sign(t, claims("login-0001"))
	actor, err := v.CustomerActor(metadata.Pairs("authorization", "Bearer "+tok))
	if err != nil || actor != "customer:login-0001" {
		t.Fatalf("actor = %q, err = %v", actor, err)
	}
	if actor, err := v.CustomerActor(metadata.Pairs("authorization", "bearer "+tok)); err != nil || actor != "customer:login-0001" {
		t.Fatalf("lower-case scheme: %q %v", actor, err)
	}
	for name, md := range map[string]metadata.MD{
		"missing":  {},
		"repeated": metadata.Pairs("authorization", "Bearer "+tok, "authorization", "Bearer "+tok),
		"basic":    metadata.Pairs("authorization", "Basic "+tok),
		"no space": metadata.Pairs("authorization", "Bearer"),
		"bad":      metadata.Pairs("authorization", "Bearer x.y.z"),
	} {
		if _, err := v.CustomerActor(md); !errors.Is(err, usertoken.ErrBadToken) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestParseRSAPublicKey(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	if k, err := usertoken.ParseRSAPublicKey(idp.PublicKeyPEM(t)); err != nil || k.N.Cmp(idp.PublicKey().N) != 0 {
		t.Fatalf("key = %v, err = %v", k, err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // deliberately too small: it must be refused
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&small.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{
		"empty":   nil,
		"private": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}}),
		"garbage": pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte{1, 2, 3}}),
		"small":   pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
	} {
		if _, err := usertoken.ParseRSAPublicKey(b); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// CheckActor is the rule both services apply, whatever the certificate: a
// customer actor needs a valid token naming it; the customer plane needs a
// customer actor and its token; every other actor elsewhere needs nothing.
func TestCheckActor(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	v := verifier(t, idp)
	tokA := "Bearer " + idp.Sign(t, claims("login-a"))
	noAud := claims("login-a")
	delete(noAud, "aud")
	wrongAud := claims("login-a")
	wrongAud["aud"] = "mizan-staff-api"
	for _, c := range []struct {
		name   string
		md     metadata.MD
		actor  string
		plane  bool
		reason string // "" accepted
	}{
		{"customer actor with its token", metadata.Pairs("authorization", tokA), "customer:login-a", false, ""},
		{"customer plane with its token", metadata.Pairs("authorization", tokA), "customer:login-a", true, ""},
		{"customer actor without a token", metadata.MD{}, "customer:login-a", false, "authorization missing or repeated"},
		{"customer actor, someone else's token", metadata.Pairs("authorization", tokA), "customer:login-b", false, "actor does not match the token"},
		{"customer actor, token without aud", metadata.Pairs("authorization", "Bearer "+idp.Sign(t, noAud)), "customer:login-a", false, "audience"},
		{"customer actor, token for another aud", metadata.Pairs("authorization", "Bearer "+idp.Sign(t, wrongAud)), "customer:login-a", false, "audience"},
		{"customer plane, staff actor", metadata.Pairs("authorization", tokA), "user:alice", true, "actor does not match the token"},
		{"customer plane, no token", metadata.MD{}, "system:x", true, "authorization missing or repeated"},
		{"staff actor elsewhere", metadata.MD{}, "user:alice", false, ""},
		{"job actor elsewhere", metadata.MD{}, "system:eod", false, ""},
	} {
		err := v.CheckActor(c.md, c.actor, c.plane)
		if usertoken.RefusalReason(err) != c.reason || (c.reason == "") != (err == nil) {
			t.Errorf("%s: err = %v, want reason %q", c.name, err, c.reason)
		}
	}
	// Staff and job actors elsewhere need no verifier at all.
	var none *usertoken.Verifier
	if err := none.CheckActor(metadata.MD{}, "system:eod", false); err != nil {
		t.Fatalf("nil verifier, job actor: %v", err)
	}
	if err := none.CheckActor(metadata.Pairs("authorization", tokA), "customer:login-a", false); usertoken.RefusalReason(err) != "verifier not configured" {
		t.Fatalf("nil verifier, customer actor: %v", err)
	}
}
