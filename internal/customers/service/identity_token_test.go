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
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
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

// The customer plane (Kong, as onboarding) must carry the customer's token,
// and the actor must be the token's subject. Any certificate claiming a
// customer actor must carry that customer's token too.
func TestCertIdentityVerifiesTheCustomerToken(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	idp := usertokentest.NewIssuer(t)
	forger := usertokentest.NewIssuer(t)
	ident := CertIdentity{CustomerTokens: idp.Verifier(testIssuer)}
	now := time.Now()
	good := "Bearer " + idp.Token(t, "login-a", testIssuer, now, 5*time.Minute)

	id, err := ident.Identity(verifiedAs(t, ca, Onboarding, ActorHeader, "customer:login-a", "authorization", good))
	if err != nil || id.Service != Onboarding || id.Actor != "customer:login-a" {
		t.Fatalf("valid token: id = %+v, err = %v", id, err)
	}

	for name, kv := range map[string][]string{
		"no token":       {ActorHeader, "customer:login-a"},
		"forged token":   {ActorHeader, "customer:login-a", "authorization", "Bearer " + forger.Token(t, "login-a", testIssuer, now, 5*time.Minute)},
		"expired token":  {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Token(t, "login-a", testIssuer, now.Add(-time.Hour), 5*time.Minute)},
		"other issuer":   {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Token(t, "login-a", "someone-else", now, 5*time.Minute)},
		"someone else's": {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Token(t, "login-b", testIssuer, now, 5*time.Minute)},
		"staff actor":    {ActorHeader, "user:alice", "authorization", good},
		"job actor":      {ActorHeader, "system:eod", "authorization", good},
		"not a bearer":   {ActorHeader, "customer:login-a", "authorization", "Basic " + good[len("Bearer "):]},
		"two tokens":     {ActorHeader, "customer:login-a", "authorization", good, "authorization", good},
		"no audience": {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Sign(t, map[string]any{
			"iss": testIssuer, "sub": "login-a", "iat": now.Unix(), "exp": now.Unix() + 300})},
		"wrong audience": {ActorHeader, "customer:login-a", "authorization", "Bearer " + idp.Sign(t, map[string]any{
			"iss": testIssuer, "aud": "mizan-staff-api", "sub": "login-a", "iat": now.Unix(), "exp": now.Unix() + 300})},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ident.Identity(verifiedAs(t, ca, Onboarding, kv...))
			if status.Code(err) != codes.Unauthenticated ||
				customerserr.Reason(err) != customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING) {
				t.Fatalf("err = %v, want UNAUTHENTICATED IDENTITY_MISSING", err)
			}
		})
	}

	// Without a verifier the customer plane is refused, not trusted.
	if _, err := (CertIdentity{}).Identity(verifiedAs(t, ca, Onboarding, ActorHeader, "customer:login-a", "authorization", good)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no verifier: err = %v, want UNAUTHENTICATED", err)
	}

	// No certificate asserts a customer actor on its word: payments (which
	// forwards the token of the request it serves), the harness, staff
	// services, any other. With the matching token it is accepted.
	for _, svc := range []string{Payments, Prove, StaffAPI, Console, AML, "eod"} {
		if _, err := ident.Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a")); status.Code(err) != codes.Unauthenticated ||
			customerserr.Reason(err) != customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING) {
			t.Errorf("%s claiming customer:login-a without a token: err = %v", svc, err)
		}
		if _, err := ident.Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a", "authorization",
			"Bearer "+idp.Token(t, "login-b", testIssuer, now, 5*time.Minute))); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s claiming customer:login-a with login-b's token: err = %v", svc, err)
		}
		id, err := ident.Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a", "authorization", good))
		if err != nil || id.Service != svc || id.Actor != "customer:login-a" {
			t.Errorf("%s with the matching token: id = %+v, err = %v", svc, id, err)
		}
		// Without a verifier, a customer actor is refused from anyone.
		if _, err := (CertIdentity{}).Identity(verifiedAs(t, ca, svc, ActorHeader, "customer:login-a", "authorization", good)); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s, no verifier: err = %v", svc, err)
		}
	}

	// Staff and job actors off the customer plane need no token, verifier
	// or not.
	for _, c := range []struct{ svc, actor string }{
		{Payments, "system:payments-recovery"}, {StaffAPI, "user:alice"}, {Console, "user:alice"}, {AML, "system:aml"}, {Prove, "system:prove"},
	} {
		for _, ident := range []CertIdentity{ident, {}} {
			id, err := ident.Identity(verifiedAs(t, ca, c.svc, ActorHeader, c.actor))
			if err != nil || id.Service != c.svc || id.Actor != c.actor {
				t.Fatalf("%s as %s: id = %+v, err = %v", c.svc, c.actor, id, err)
			}
		}
	}
}

// MetadataIdentity (tests and GRPC_INSECURE_FOR_TESTS) applies the same
// customer-actor rule when given a verifier, so integration tests can run
// it end to end; without one it is unchanged.
func TestMetadataIdentityCustomerToken(t *testing.T) {
	idp := usertokentest.NewIssuer(t)
	in := func(kv ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(kv...))
	}
	ident := MetadataIdentity{CustomerTokens: idp.Verifier(testIssuer)}
	good := "Bearer " + idp.Token(t, "login-a", testIssuer, time.Now(), 5*time.Minute)
	if _, err := ident.Identity(in(ServiceHeader, Payments, ActorHeader, "customer:login-a", "authorization", good)); err != nil {
		t.Fatalf("matching token: %v", err)
	}
	if _, err := ident.Identity(in(ServiceHeader, Payments, ActorHeader, "customer:login-a")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: %v", err)
	}
	if _, err := ident.Identity(in(ServiceHeader, Onboarding, ActorHeader, "user:alice", "authorization", good)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("onboarding, staff actor: %v", err)
	}
	if _, err := (MetadataIdentity{}).Identity(in(ServiceHeader, Payments, ActorHeader, "customer:login-a")); err != nil {
		t.Fatalf("no verifier: unchanged, got %v", err)
	}
}
