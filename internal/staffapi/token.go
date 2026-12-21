// Package staffapi is the staff API (P6.3): the backend of the operations
// console. Kong routes the staff plane to it; it verifies the person's
// Keycloak access token itself, decides from the token's realm roles which
// RPCs the person may call (deny by default), and calls the customers,
// payments and ledger services over mutual TLS as its own identity with
// x-mizan-actor: user:<sub>. See docs/design/staff-api.md.
package staffapi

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
)

// Token limits. Keycloak's realm issues 5-minute access tokens
// (accessTokenLifespan 300); a token that claims to live longer is refused
// even if it is correctly signed.
const (
	DefaultMaxLifetime = 5 * time.Minute
	DefaultLeeway      = 30 * time.Second
	// maxTokenBytes bounds the work an unauthenticated caller can cause.
	maxTokenBytes = 8 << 10
)

// subPattern is the shape of the token's subject, the same the backends
// accept after "user:" in x-mizan-actor.
var subPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ErrBadToken is every token refusal. The reason is kept out of the error
// the caller sees; the audit log records it.
var ErrBadToken = errors.New("staffapi: token refused")

// tokenError carries why a token was refused, for the audit log only.
type tokenError struct{ reason string }

func (e *tokenError) Error() string { return "staffapi: token refused: " + e.reason }
func (e *tokenError) Is(target error) bool {
	return target == ErrBadToken
}

func refuse(reason string) error { return &tokenError{reason: reason} }

// RefusalReason returns the short reason a token was refused, or "".
func RefusalReason(err error) string {
	var te *tokenError
	if errors.As(err, &te) {
		return te.reason
	}
	return ""
}

// Claims are what the staff API takes from a verified token.
type Claims struct {
	Subject   string    // the Keycloak user id
	Roles     []string  // realm_access.roles, as issued
	ClientID  string    // azp: the OIDC client the person signed in through
	IssuedAt  time.Time // iat
	ExpiresAt time.Time // exp
}

// Verifier checks Keycloak access tokens against one pinned RS256 key. It
// does not fetch keys (no JWKS over the network): the realm's key is pinned,
// as Kong pins it, so a key rotation is a configuration change.
type Verifier struct {
	Key         *rsa.PublicKey
	Issuer      string        // exact iss, e.g. https://localhost:8543/realms/mizan-staff
	Audience    string        // must be in aud, e.g. mizan-staff-api
	MaxLifetime time.Duration // exp - iat; default DefaultMaxLifetime
	Leeway      time.Duration // clock skew allowed on exp, iat, nbf; default DefaultLeeway
	Now         func() time.Time
}

// ParseRSAPublicKey reads a PEM "PUBLIC KEY" (PKIX) holding an RSA key of at
// least 2048 bits, the form make secrets writes (.secrets/keycloak_realm_rsa.pub).
func ParseRSAPublicKey(pemBytes []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("staffapi: no PEM PUBLIC KEY block")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("staffapi: parse public key: %w", err)
	}
	rk, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("staffapi: public key is not RSA")
	}
	if rk.N.BitLen() < 2048 {
		return nil, errors.New("staffapi: RSA key shorter than 2048 bits")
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
	Iss         string          `json:"iss"`
	Sub         string          `json:"sub"`
	Aud         json.RawMessage `json:"aud"`
	Exp         *json.Number    `json:"exp"`
	Iat         *json.Number    `json:"iat"`
	Nbf         *json.Number    `json:"nbf"`
	Typ         string          `json:"typ"`
	Azp         string          `json:"azp"`
	RealmAccess struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
}

// Verify checks raw (the compact JWS, without "Bearer ") and returns its
// claims. It refuses: anything but RS256 (alg none, HS256 with the public
// key as secret, PS256...), a header that names keys or critical extensions,
// a bad signature, another issuer, a missing audience, a token without exp
// or iat, an expired or not-yet-valid one, one issued in the future, one
// that lives longer than MaxLifetime, a token that is not an access token
// (typ Bearer), and a subject the backends would not accept.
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
	if p.Typ != "Bearer" {
		return Claims{}, refuse("not an access token")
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
	c := Claims{Subject: p.Sub, IssuedAt: iat, ExpiresAt: exp, Roles: append([]string(nil), p.RealmAccess.Roles...)}
	if subPattern.MatchString(p.Azp) {
		c.ClientID = p.Azp
	}
	return c, nil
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
