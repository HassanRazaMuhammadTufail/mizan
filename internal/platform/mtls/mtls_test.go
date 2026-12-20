package mtls_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

// serve accepts one connection on a TLS listener and reports the peer name
// the server saw, or the handshake error.
func serve(t *testing.T, server mtls.Files) (addr string, result <-chan error, name <-chan string) {
	t.Helper()
	cfg, err := mtls.ServerConfig(server)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	errc := make(chan error, 1)
	namec := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			errc <- err
			return
		}
		defer func() { _ = c.Close() }()
		tc := c.(*tls.Conn)
		if err := tc.HandshakeContext(context.Background()); err != nil {
			errc <- err
			return
		}
		n, err := mtls.PeerName(tc.ConnectionState())
		namec <- n
		errc <- err
	}()
	return ln.Addr().String(), errc, namec
}

func dial(addr string, cfg *tls.Config) error {
	c, err := (&tls.Dialer{Config: cfg}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	// In TLS 1.3 the server checks the client's certificate after the
	// client's side of the handshake is done; a read surfaces its alert.
	_ = c.SetDeadline(deadline())
	_, err = c.Write([]byte("x"))
	if err == nil {
		_, err = c.Read(make([]byte, 1))
	}
	if errors.Is(err, io.EOF) || isTimeout(err) {
		return nil
	}
	return err
}

func TestHandshakeAndPeerName(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	addr, errc, namec := serve(t, ca.Issue("ledger"))
	cfg, err := mtls.ClientConfig(ca.Issue("payments"), "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if err := dial(addr, cfg); err != nil {
		t.Fatalf("dial: %v", err)
	}
	if n := <-namec; n != "payments" {
		t.Errorf("peer name = %q, want payments", n)
	}
	if err := <-errc; err != nil {
		t.Errorf("server: %v", err)
	}
}

func TestHandshakeRefusals(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	other := mtlstest.NewCA(t, "other CA")
	server := ca.Issue("ledger")
	payments := ca.Issue("payments")

	noCert := mustClient(t, payments, "ledger")
	noCert.Certificates = nil
	tls12 := mustClient(t, payments, "ledger")
	tls12.MinVersion, tls12.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	foreign := mustClient(t, other.Issue("payments"), "ledger")
	foreign.RootCAs = mustClient(t, payments, "ledger").RootCAs // trusts the server, but its own cert is from another CA
	wrongName := mustClient(t, payments, "customers")           // the server is not "customers"

	for name, cfg := range map[string]*tls.Config{
		"no client certificate":    noCert,
		"TLS 1.2":                  tls12,
		"certificate of other CA":  foreign,
		"server name not verified": wrongName,
	} {
		t.Run(name, func(t *testing.T) {
			addr, errc, _ := serve(t, server)
			if err := dial(addr, cfg); err == nil {
				t.Error("client handshake succeeded")
			}
			if err := <-errc; err == nil {
				t.Error("server accepted the connection")
			}
		})
	}
}

func mustClient(t *testing.T, f mtls.Files, server string) *tls.Config {
	t.Helper()
	cfg, err := mtls.ClientConfig(f, server)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestConfigsRequireTLS13AndClientCerts(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	s, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	if s.MinVersion != tls.VersionTLS13 || s.ClientAuth != tls.RequireAndVerifyClientCert || s.ClientCAs == nil {
		t.Errorf("server config = min %x auth %v", s.MinVersion, s.ClientAuth)
	}
	c := mustClient(t, ca.Issue("payments"), "ledger")
	if c.MinVersion != tls.VersionTLS13 || c.ServerName != "ledger" || c.RootCAs == nil || c.InsecureSkipVerify {
		t.Errorf("client config = %+v", c)
	}
	if _, err := mtls.ClientConfig(ca.Issue("payments"), ""); err == nil {
		t.Error("client config without server name accepted")
	}
}

func TestLoadErrors(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	good := ca.Issue("ledger")
	empty := t.TempDir() + "/empty.pem"
	if err := os.WriteFile(empty, []byte("not pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]mtls.Files{
		"no files":     {},
		"missing cert": {Cert: good.Cert + ".nope", Key: good.Key, CA: good.CA},
		"missing CA":   {Cert: good.Cert, Key: good.Key, CA: good.CA + ".nope"},
		"empty CA":     {Cert: good.Cert, Key: good.Key, CA: empty},
		"key mismatch": {Cert: good.Cert, Key: ca.Issue("payments").Key, CA: good.CA},
	} {
		if _, err := mtls.ServerConfig(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadFiles(t *testing.T) {
	env := map[string]string{"TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k"}
	l := config.NewLoader(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, os.ReadFile)
	f := mtls.LoadFiles(l)
	if f.Cert != "/c" || f.Key != "/k" || l.Err() == nil {
		t.Errorf("files = %+v, err = %v", f, l.Err())
	}
}

func TestName(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	leaf := func(f mtls.Files) *x509.Certificate {
		b, err := os.ReadFile(f.Cert)
		if err != nil {
			t.Fatal(err)
		}
		blk, _ := pem.Decode(b)
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if n, err := mtls.Name(leaf(ca.Issue("payments"))); err != nil || n != "payments" {
		t.Errorf("name = %q, %v", n, err)
	}
	for name, c := range map[string]*x509.Certificate{
		"nil":          nil,
		"bad CN":       leaf(ca.Issue("Not A Service")),
		"with URI SAN": leaf(ca.IssueWith("payments", mtlstest.Options{URIs: []string{"spiffe://mizan/customers"}})),
	} {
		if n, err := mtls.Name(c); err == nil {
			t.Errorf("%s: name %q accepted", name, n)
		}
	}
	if _, err := mtls.PeerName(tls.ConnectionState{}); !errors.Is(err, mtls.ErrNoVerifiedPeer) {
		t.Errorf("unverified state: %v", err)
	}
}

func deadline() time.Time { return time.Now().Add(2 * time.Second) }

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
