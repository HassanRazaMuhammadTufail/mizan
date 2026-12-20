// Package mtls builds the mutual-TLS configurations services use between
// each other (ADR-007) and reads a caller's service name from its verified
// certificate.
//
// Both sides require TLS 1.3. A server requires a client certificate and
// verifies it against the CA; a client verifies the server's certificate
// and name against the same CA. Certificates and keys are read from files,
// whose paths come from configuration, never their contents.
//
// # Which name is the service
//
// A service's name is the Common Name of its verified leaf certificate.
// scripts/certs.sh issues one certificate per service with CN = service name
// and DNS SANs "<service>" and "localhost". The DNS SANs name hosts a
// certificate may serve, not who holds it: every leaf carries "localhost",
// so a DNS SAN cannot identify a caller. URI SANs (SPIFFE ids) would be the
// right place for an identity, but certs.sh issues none; a certificate that
// carries one is refused rather than silently judged by its CN, so the rule
// must be revisited (not bypassed) when step-ca issues SPIFFE ids.
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
)

// Files names the PEM files of one service's identity.
type Files struct {
	Cert string // the service's certificate (leaf first, then any intermediates)
	Key  string // its private key
	CA   string // the CA bundle that peers' certificates must chain to
}

// LoadFiles reads TLS_CERT_FILE, TLS_KEY_FILE and TLS_CA_FILE through l.
// Each is required; problems are collected in l.
func LoadFiles(l *config.Loader) Files {
	return Files{
		Cert: l.Required("TLS_CERT_FILE"),
		Key:  l.Required("TLS_KEY_FILE"),
		CA:   l.Required("TLS_CA_FILE"),
	}
}

// namePattern is the shape of a service name, the same one the ledger
// database accepts for mizan.service.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)

// ServerConfig returns a TLS 1.3 server configuration that presents the
// certificate in f and requires every client to present a certificate that
// chains to f.CA and is valid for client authentication.
func ServerConfig(f Files) (*tls.Config, error) {
	cert, pool, err := load(f)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}, nil
}

// ClientConfig returns a TLS 1.3 client configuration that presents the
// certificate in f and accepts a server only if its certificate chains to
// f.CA and is valid for serverName.
func ClientConfig(f Files, serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, errors.New("mtls: client needs the server's name")
	}
	cert, pool, err := load(f)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
	}, nil
}

func load(f Files) (tls.Certificate, *x509.CertPool, error) {
	if f.Cert == "" || f.Key == "" || f.CA == "" {
		return tls.Certificate{}, nil, errors.New("mtls: certificate, key and CA files are all required")
	}
	cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
	if err != nil {
		// The paths are not secret and are what an operator needs to fix.
		return tls.Certificate{}, nil, fmt.Errorf("mtls: load key pair %s, %s: %w", f.Cert, f.Key, err)
	}
	caPEM, err := os.ReadFile(f.CA)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("mtls: read CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return tls.Certificate{}, nil, fmt.Errorf("mtls: no certificates in CA file %s", f.CA)
	}
	return cert, pool, nil
}

// ErrNoVerifiedPeer means the connection has no verified client certificate.
var ErrNoVerifiedPeer = errors.New("mtls: no verified peer certificate")

// PeerName returns the service name of the peer of a connection whose
// certificate was verified during the handshake. Only verified chains are
// read: a certificate the peer merely presented names nobody.
func PeerName(cs tls.ConnectionState) (string, error) {
	if len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
		return "", ErrNoVerifiedPeer
	}
	return Name(cs.VerifiedChains[0][0])
}

// Name returns the service name a leaf certificate stands for: its Common
// Name (see the package comment). The certificate must already be verified.
func Name(leaf *x509.Certificate) (string, error) {
	if leaf == nil {
		return "", ErrNoVerifiedPeer
	}
	if len(leaf.URIs) > 0 {
		return "", errors.New("mtls: certificate has URI SANs; identity from URI SANs is not supported yet")
	}
	cn := leaf.Subject.CommonName
	if !namePattern.MatchString(cn) {
		return "", fmt.Errorf("mtls: certificate common name %q is not a service name", cn)
	}
	return cn, nil
}
