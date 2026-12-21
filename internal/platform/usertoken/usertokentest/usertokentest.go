// Package usertokentest is a throwaway customer identity provider for tests
// and the proof harness: an RSA key made at start, tokens shaped like the
// ones deploy/kong/customer-token.sh mints (RS256, iss, sub, iat, exp), and
// a gRPC client interceptor that stands in for Kong on the customer plane.
// Nothing is read from .secrets/.
package usertokentest

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
)

// Audience is the aud every token here carries: the customer API's.
const Audience = "mizan-customer-api"

// Issuer signs tokens with its own key.
type Issuer struct{ key *rsa.PrivateKey }

// New makes an issuer with a fresh 2048-bit key.
func New() (*Issuer, error) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return &Issuer{key: k}, nil
}

// NewIssuer is New for tests.
func NewIssuer(t testing.TB) *Issuer {
	t.Helper()
	i, err := New()
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// PublicKey is the key a verifier pins.
func (i *Issuer) PublicKey() *rsa.PublicKey { return &i.key.PublicKey }

// PublicPEM is the public key as make secrets writes it (PEM PUBLIC KEY).
func (i *Issuer) PublicPEM() ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(&i.key.PublicKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// PublicKeyPEM is PublicPEM for tests.
func (i *Issuer) PublicKeyPEM(t testing.TB) []byte {
	t.Helper()
	b, err := i.PublicPEM()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// SignClaims signs any claims, RS256, header {"alg":"RS256","typ":"JWT"}.
func (i *Issuer) SignClaims(claims map[string]any) (string, error) {
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString
	signing := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(body)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc(sig), nil
}

// Sign is SignClaims for tests.
func (i *Issuer) Sign(t testing.TB, claims map[string]any) string {
	t.Helper()
	tok, err := i.SignClaims(claims)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Mint is a token for sub from iss, for Audience, issued now, living ttl:
// the shape deploy/kong/customer-token.sh mints.
func (i *Issuer) Mint(sub, iss string, ttl time.Duration) (string, error) {
	now := time.Now()
	return i.SignClaims(map[string]any{"iss": iss, "aud": Audience, "sub": sub, "iat": now.Unix(), "exp": now.Add(ttl).Unix()})
}

// Token is a token for sub from iss, for Audience, issued at, living ttl.
func (i *Issuer) Token(t testing.TB, sub, iss string, at time.Time, ttl time.Duration) string {
	t.Helper()
	return i.Sign(t, map[string]any{"iss": iss, "aud": Audience, "sub": sub, "iat": at.Unix(), "exp": at.Add(ttl).Unix()})
}

// Verifier is a verifier that trusts this issuer as iss, for Audience.
func (i *Issuer) Verifier(iss string) *usertoken.Verifier {
	return &usertoken.Verifier{Key: i.PublicKey(), Issuer: iss, Audience: Audience}
}

// KongInterceptor stands in for whatever puts the customer's token on a
// call: Kong on the customer plane, or payments forwarding the token of the
// request it serves. A call whose outgoing x-mizan-actor is customer:<sub>
// and that carries no authorization gets a fresh token for sub from iss.
// Any other call is sent as it is, so a caller that speaks for staff or a
// job, or that sets its own authorization, still meets the service's
// refusal.
func (i *Issuer) KongInterceptor(iss string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		if actor := md.Get("x-mizan-actor"); len(actor) == 1 && len(md.Get(usertoken.AuthorizationHeader)) == 0 {
			if sub, ok := strings.CutPrefix(actor[0], usertoken.CustomerActorPrefix); ok {
				tok, err := i.Mint(sub, iss, 5*time.Minute)
				if err != nil {
					return err
				}
				ctx = metadata.AppendToOutgoingContext(ctx, usertoken.AuthorizationHeader, "Bearer "+tok)
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}
