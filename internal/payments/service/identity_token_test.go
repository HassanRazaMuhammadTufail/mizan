package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
)

const testIssuer = "mizan-customer-idp-demo"

// verifiedAs is a call whose peer presented, and had verified, a
// certificate for name, with incoming metadata kv.
func verifiedAs(t *testing.T, ca *mtlstest.CA, name string, kv ...string) context.Context {
	t.Helper()
	b, err := os.ReadFile(ca.Issue(name).Cert)
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(b)
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx := peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{
		State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}},
	}})
	return metadata.NewIncomingContext(ctx, metadata.Pairs(kv...))
}

// The customer plane (Kong, as api) must carry the customer's token, and
// the actor must be the token's subject. Service callers are unchanged.
func TestCertIdentityVerifiesTheCustomerToken(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	idp := usertokentest.NewIssuer(t)
	forger := usertokentest.NewIssuer(t)
	ident := CertIdentity{CustomerTokens: idp.Verifier(testIssuer)}
	now := time.Now()
	good := "Bearer " + idp.Token(t, "login-a", testIssuer, now, 5*time.Minute)

	c, err := ident.Identity(verifiedAs(t, ca, API, ActorHeader, "customer:login-a", ClientIDHeader, "mobile-app", "authorization", good))
	if err != nil || c.Service != API || c.Actor != "customer:login-a" || c.ClientID != "mobile-app" {
		t.Fatalf("valid token: %+v, err = %v", c, err)
	}

	for name, kv := range map[string][]string{
		"no token":       {ActorHeader, "customer:login-a"},
		"forged token":   {ActorHeader, "customer:login-a", "authorization", "Bearer " + forger.Token(t, "login-a", testIssuer, now, 5*time.Minute)},
		"expired token":  {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Token(t, "login-a", testIssuer, now.Add(-time.Hour), 5*time.Minute)},
		"someone else's": {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Token(t, "login-b", testIssuer, now, 5*time.Minute)},
		"staff actor":    {ActorHeader, "user:alice", "authorization", good},
		"job actor":      {ActorHeader, "system:eod", "authorization", good},
		"no audience": {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Sign(t, map[string]any{
			"iss": testIssuer, "sub": "login-a", "iat": now.Unix(), "exp": now.Unix() + 300})},
		"wrong audience": {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Sign(t, map[string]any{
			"iss": testIssuer, "aud": "mizan-staff-api", "sub": "login-a", "iat": now.Unix(), "exp": now.Unix() + 300})},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ident.Identity(verifiedAs(t, ca, API, append(kv, ClientIDHeader, "mobile-app")...))
			wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
		})
	}

	// Without a verifier the customer plane is refused, not trusted.
	_, err = (CertIdentity{}).Identity(verifiedAs(t, ca, API, ActorHeader, "customer:login-a", ClientIDHeader, "mobile-app", "authorization", good))
	wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)

	// No certificate asserts a customer actor on its word.
	for _, svc := range []string{Prove, Console, StaffAPI, Recon, "customers"} {
		_, err := ident.Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a"))
		wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
		c, err := ident.Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a", "authorization", good))
		if err != nil || c.Service != svc || c.Actor != "customer:login-a" {
			t.Errorf("%s with the matching token: %+v, err = %v", svc, c, err)
		}
		_, err = (CertIdentity{}).Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a", "authorization", good))
		wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
	}

	// Staff and job actors off the customer plane need no token.
	for _, s := range []struct{ svc, actor string }{
		{StaffAPI, "user:alice"}, {Console, "user:alice"}, {Recon, "system:recon"}, {Prove, "system:prove"},
	} {
		for _, ident := range []CertIdentity{ident, {}} {
			c, err := ident.Identity(verifiedAs(t, ca, s.svc, ActorHeader, s.actor))
			if err != nil || c.Service != s.svc || c.Actor != s.actor {
				t.Fatalf("%s as %s: %+v, err = %v", s.svc, s.actor, c, err)
			}
		}
	}
}
