package main

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 -- RFC 6238 TOTP is HMAC-SHA1, as Keycloak's realm sets it
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

// The edge as a client outside Mizan reaches it (make demo-full): Kong on
// kong:8443, one TLS listener for both planes, told apart by :authority;
// Keycloak's token endpoint for staff. Nothing here presents a client
// certificate: a customer has an API client key and a customer token, a
// member of staff a Keycloak access token.
const (
	kongAddr      = "kong:8443"
	apiHost       = "api.localhost"                                                          // the customer plane
	staffHost     = "staff.localhost"                                                        // the staff plane (the staff API)
	keycloakToken = "https://keycloak:8443/realms/mizan-staff/protocol/openid-connect/token" // #nosec G101 -- a URL, not a credential
	// The customer identity provider Kong trusts. Mizan does not build it;
	// deploy/kong/customer-token.sh stands in for it with the same key.
	customerIssuer = "mizan-customer-idp-demo"
	// The audience customers and payments require (Kong cannot check it).
	customerAudience = "mizan-customer-api"
	// The Keycloak client with the password + TOTP grant. The realm says it
	// is for scripted checks of the local stack only.
	staffClient = "mizan-edge-check"
	demoSecrets = "/run/secrets/demo/" // #nosec G101 -- a directory, not a credential
)

func secret(name string) (string, error) {
	b, err := os.ReadFile(demoSecrets + name) // #nosec G304 -- fixed names under the demo's secrets mount
	if err != nil {
		return "", fmt.Errorf("demo secret %s: %w (make demo-full mounts it from .secrets/)", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func edgeTLS(serverName string) (*tls.Config, error) {
	ca, err := os.ReadFile("/certs/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("ca.crt: no certificate")
	}
	return &tls.Config{RootCAs: pool, ServerName: serverName, MinVersion: tls.VersionTLS12}, nil
}

// dialKong opens a gRPC connection to Kong for one plane (apiHost or
// staffHost): TLS to Kong's certificate for that name, :authority the plane.
func dialKong(host string) (*grpc.ClientConn, error) {
	cfg, err := edgeTLS(host)
	if err != nil {
		return nil, err
	}
	return grpc.NewClient(kongAddr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)), grpc.WithAuthority(host))
}

// withToken is ctx carrying a bearer token (and, on the customer plane, the
// API client key) as Kong expects them. Nothing else: Kong sets the actor.
func withToken(ctx context.Context, token string, kv ...string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, append([]string{"authorization", "Bearer " + token}, kv...)...)
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// customerToken mints a customer token for a login subject the way
// deploy/kong/customer-token.sh does: RS256 with .secrets/customer_idp_rsa.key,
// five minutes. It stands in for the bank's customer identity service.
func customerToken(sub string) (string, error) {
	pemKey, err := secret("customer_idp_rsa.key")
	if err != nil {
		return "", err
	}
	blk, _ := pem.Decode([]byte(pemKey))
	if blk == nil {
		return "", errors.New("customer_idp_rsa.key: no PEM block")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		var ok bool
		if key, ok = k.(*rsa.PrivateKey); !ok {
			return "", errors.New("customer_idp_rsa.key: not an RSA key")
		}
	} else if key, err = x509.ParsePKCS1PrivateKey(blk.Bytes); err != nil {
		return "", fmt.Errorf("customer_idp_rsa.key: %w", err)
	}
	now := time.Now().Unix()
	head := b64url([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{"iss": customerIssuer, "aud": customerAudience, "sub": sub, "iat": now, "exp": now + 300})
	if err != nil {
		return "", err
	}
	signing := head + "." + b64url(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64url(sig), nil
}

// customerCtx is ctx for a call through Kong as the customer with this
// login subject, from the mobile-app API client.
func customerCtx(ctx context.Context, sub string) (context.Context, error) {
	tok, err := customerToken(sub)
	if err != nil {
		return nil, err
	}
	key, err := secret("kong_key_mobile_app")
	if err != nil {
		return nil, err
	}
	return withToken(ctx, tok, "apikey", key), nil
}

// totp is the current RFC 6238 code (SHA-1, 6 digits, 30 s) for a Keycloak
// OTP secret; Keycloak's key is the secret string's bytes.
func totp(secret string, at time.Time) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/30)) // #nosec G115 -- the clock is after 1970
	m := hmac.New(sha1.New, []byte(secret))
	m.Write(counter[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1_000_000)
}

var keycloakHTTP = &http.Client{Timeout: 20 * time.Second}

// staffLogin signs a member of staff in at Keycloak (password and TOTP,
// through the scripted-check client) and returns their access token. The
// realm refuses a TOTP code used twice, so each person signs in once a run.
func staffLogin(ctx context.Context, user string) (string, error) {
	clientSecret, err := secret("keycloak_edge_check_secret")
	if err != nil {
		return "", err
	}
	password, err := secret("keycloak_" + user + "_password")
	if err != nil {
		return "", err
	}
	otp, err := secret("keycloak_" + user + "_totp")
	if err != nil {
		return "", err
	}
	cfg, err := edgeTLS("keycloak")
	if err != nil {
		return "", err
	}
	keycloakHTTP.Transport = &http.Transport{TLSClientConfig: cfg}
	form := url.Values{"grant_type": {"password"}, "client_id": {staffClient}, "client_secret": {clientSecret},
		"username": {user}, "password": {password}, "totp": {totp(otp, time.Now())}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, keycloakToken, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := keycloakHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("keycloak sign-in of %s: HTTP %d %s", user, resp.StatusCode, out.Error)
	}
	return out.AccessToken, nil
}
