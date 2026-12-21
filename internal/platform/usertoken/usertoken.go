// Package usertoken verifies an end user's access token (a compact RS256
// JWS) against one pinned public key: the same key Kong pins for that
// issuer. It never fetches keys over the network (no JWKS), so a key
// rotation is a configuration change in Kong and in every verifier.
//
// The customers and payments services use it for defence in depth on the
// customer plane: Kong checks the customer's token and sets
// x-mizan-actor customer:<sub>; the service checks the same token again
// (Kong forwards the authorization header) and refuses an actor the token
// does not name. See docs/runbooks/edge.md, "The customer token, checked twice".
package usertoken

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
)

// Limits. Kong refuses a customer token that lives longer than 15 minutes
// (maximum_expiration 900 on the customer routes); so does the verifier.
const (
	DefaultMaxLifetime = 15 * time.Minute
	DefaultLeeway      = 30 * time.Second
	// maxTokenBytes bounds the work an unauthenticated caller can cause.
	maxTokenBytes = 8 << 10
	// AuthorizationHeader is the gRPC metadata key Kong forwards the token in.
	AuthorizationHeader = "authorization"
	// CustomerActorPrefix is how a customer actor is written in x-mizan-actor.
	CustomerActorPrefix = "customer:"
)

// subPattern is the subject's shape: what Kong accepts and what the
// services accept after "customer:" in x-mizan-actor.
var subPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ErrBadToken is every refusal. RefusalReason says why, in a few words that
// name no claim values.
var ErrBadToken = errors.New("usertoken: token refused")

type tokenError struct{ reason string }

func (e *tokenError) Error() string        { return "usertoken: token refused: " + e.reason }
func (e *tokenError) Is(target error) bool { return target == ErrBadToken }

func refuse(reason string) error { return &tokenError{reason: reason} }

// RefusalReason returns the short reason a token was refused, or "".
func RefusalReason(err error) string {
	var te *tokenError
	if errors.As(err, &te) {
		return te.reason
	}
	return ""
}

// Claims are what a verified token says.
type Claims struct {
	Subject   string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// Verifier checks tokens from one issuer, signed with one pinned RS256 key.
type Verifier struct {
	Key    *rsa.PublicKey
	Issuer string // exact iss, required
	// Audience must be in aud, required. Kong's jwt plugin cannot check aud,
	// so the services are the only check on it.
	Audience    string
	MaxLifetime time.Duration // exp - iat; default DefaultMaxLifetime
	Leeway      time.Duration // clock skew allowed on exp, iat, nbf; default DefaultLeeway
	Now         func() time.Time
}

// ParseRSAPublicKey reads a PEM "PUBLIC KEY" (PKIX) holding an RSA key of at
// least 2048 bits, the form make secrets writes (.secrets/customer_idp_rsa.pub).
func ParseRSAPublicKey(pemBytes []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("usertoken: no PEM PUBLIC KEY block")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("usertoken: parse public key: %w", err)
	}
	rk, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("usertoken: public key is not RSA")
	}
	if rk.N.BitLen() < 2048 {
		return nil, errors.New("usertoken: RSA key shorter than 2048 bits")
	}
	return rk, nil
}

type header struct {
	Alg  string          `json:"alg"`
	Typ  string          `json:"typ"`
	Kid  string          `json:"kid"`
	Crit json.RawMessage `json:"crit"`
	Jku  json.RawMessage `json:"jku"`
	Jwk  json.RawMessage `json:"jwk"`
	X5u  json.RawMessage `json:"x5u"`
	X5c  json.RawMessage `json:"x5c"`
}

type payload struct {
	Iss string          `json:"iss"`
	Sub string          `json:"sub"`
	Aud json.RawMessage `json:"aud"`
	Exp *json.Number    `json:"exp"`
	Iat *json.Number    `json:"iat"`
	Nbf *json.Number    `json:"nbf"`
}

// Verify checks raw (the compact JWS, without "Bearer ") and returns its
// claims. It refuses anything but RS256 (alg none, HS256 with the public
// key as the secret, PS256...), a header that names keys or critical
// extensions, a bad signature, another issuer, an aud without Audience,
// a token without exp or iat, an expired or not-yet-valid
// one, one issued in the future, one that lives longer than MaxLifetime,
// and a subject the services would not accept.
func (v *Verifier) Verify(raw string) (Claims, error) {
	if v == nil || v.Key == nil || v.Issuer == "" || v.Audience == "" {
		return Claims{}, refuse("verifier not configured")
	}
	if len(raw) == 0 || len(raw) > maxTokenBytes {
		return Claims{}, refuse("size")
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return Claims{}, refuse("not a compact JWS")
	}
	hb, err := b64(parts[0])
	if err != nil {
		return Claims{}, refuse("header encoding")
	}
	var h header
	if err := strictJSON(hb, &h); err != nil {
		return Claims{}, refuse("header json")
	}
	if h.Alg != "RS256" {
		return Claims{}, refuse("alg")
	}
	if h.Typ != "" && h.Typ != "JWT" {
		return Claims{}, refuse("header typ")
	}
	if len(h.Crit) > 0 || len(h.Jku) > 0 || len(h.Jwk) > 0 || len(h.X5u) > 0 || len(h.X5c) > 0 {
		return Claims{}, refuse("header names keys or extensions")
	}
	sig, err := b64(parts[2])
	if err != nil {
		return Claims{}, refuse("signature encoding")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(v.Key, crypto.SHA256, digest[:], sig); err != nil {
		return Claims{}, refuse("signature")
	}

	// Only signed bytes are parsed from here on.
	pb, err := b64(parts[1])
	if err != nil {
		return Claims{}, refuse("payload encoding")
	}
	var p payload
	if err := strictJSON(pb, &p); err != nil {
		return Claims{}, refuse("payload json")
	}
	if p.Iss != v.Issuer {
		return Claims{}, refuse("issuer")
	}
	if !hasAudience(p.Aud, v.Audience) {
		return Claims{}, refuse("audience")
	}
	if !subPattern.MatchString(p.Sub) {
		return Claims{}, refuse("subject")
	}
	exp, ok := unix(p.Exp)
	if !ok {
		return Claims{}, refuse("exp missing")
	}
	iat, ok := unix(p.Iat)
	if !ok {
		return Claims{}, refuse("iat missing")
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	maxLife, leeway := v.MaxLifetime, v.Leeway
	if maxLife <= 0 {
		maxLife = DefaultMaxLifetime
	}
	if leeway <= 0 {
		leeway = DefaultLeeway
	}
	t := now()
	if !t.Before(exp.Add(leeway)) {
		return Claims{}, refuse("expired")
	}
	if iat.After(t.Add(leeway)) {
		return Claims{}, refuse("issued in the future")
	}
	if !exp.After(iat) || exp.Sub(iat) > maxLife {
		return Claims{}, refuse("lifetime")
	}
	if p.Nbf != nil {
		nbf, ok := unix(p.Nbf)
		if !ok || nbf.After(t.Add(leeway)) {
			return Claims{}, refuse("not yet valid")
		}
	}
	return Claims{Subject: p.Sub, IssuedAt: iat, ExpiresAt: exp}, nil
}

// CustomerActor verifies the one bearer token in md's authorization and
// returns the customer actor it names, "customer:<sub>".
func (v *Verifier) CustomerActor(md metadata.MD) (string, error) {
	auth := md.Get(AuthorizationHeader)
	if len(auth) != 1 {
		return "", refuse("authorization missing or repeated")
	}
	scheme, raw, ok := strings.Cut(auth[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", refuse("authorization scheme")
	}
	c, err := v.Verify(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	return CustomerActorPrefix + c.Subject, nil
}

// CheckActor is the customer-actor rule customers and payments apply to
// every call, whatever certificate it comes with: an actor of the form
// customer:<sub> is accepted only with a valid token in md whose subject is
// sub; no certificate may assert a customer actor on its word. On the
// customer plane (customerPlane: Kong's certificates), the actor must be
// such a customer actor. Any other actor elsewhere needs no token, and a
// nil verifier is enough for it.
func (v *Verifier) CheckActor(md metadata.MD, actor string, customerPlane bool) error {
	if !customerPlane && !strings.HasPrefix(actor, CustomerActorPrefix) {
		return nil
	}
	want, err := v.CustomerActor(md)
	if err != nil {
		return err
	}
	if actor != want {
		return refuse("actor does not match the token")
	}
	return nil
}

func b64(s string) ([]byte, error) {
	// JWS uses unpadded base64url; padding or other alphabets are refused.
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

// strictJSON decodes one JSON object and refuses trailing data. Numbers stay
// json.Number so exp and iat are not rounded through float64.
func strictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

func hasAudience(raw json.RawMessage, want string) bool {
	if len(raw) == 0 {
		return false
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return one == want
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return false
	}
	for _, a := range many {
		if a == want {
			return true
		}
	}
	return false
}

func unix(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	s, err := n.Int64()
	if err != nil || s <= 0 {
		return time.Time{}, false
	}
	return time.Unix(s, 0), true
}
