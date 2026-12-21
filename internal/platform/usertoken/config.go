package usertoken

import (
	"errors"
	"fmt"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
)

// The environment cmd/customers and cmd/payments read for the customer
// token (docs/runbooks/edge.md, "The customer token, checked twice"):
//
//	CUSTOMER_TOKEN_ISSUER        the iss the token must carry, exactly (required),
//	                             mizan-customer-idp-demo for the demo identity provider
//	CUSTOMER_TOKEN_KEY_FILE      its RS256 public key, PEM (required): the same
//	                             file Kong pins, .secrets/customer_idp_rsa.pub
//	CUSTOMER_TOKEN_AUDIENCE      required in aud when set; default empty, not checked
//	                             (the demo identity provider issues no aud)
//	CUSTOMER_TOKEN_MAX_LIFETIME  longest exp - iat accepted, default and at most 15m
//	                             (Kong's maximum_expiration on the customer routes)
const (
	EnvIssuer      = "CUSTOMER_TOKEN_ISSUER"
	EnvKeyFile     = "CUSTOMER_TOKEN_KEY_FILE"
	EnvAudience    = "CUSTOMER_TOKEN_AUDIENCE"
	EnvMaxLifetime = "CUSTOMER_TOKEN_MAX_LIFETIME"
)

// LoadCustomerVerifier builds the customer token verifier from the
// environment. Missing variables are recorded on l (reported by l.Err);
// values that are present but wrong are returned as the error.
func LoadCustomerVerifier(l *config.Loader, readFile func(string) ([]byte, error)) (*Verifier, error) {
	v := &Verifier{
		Issuer:      l.Required(EnvIssuer),
		Audience:    l.Optional(EnvAudience, ""),
		MaxLifetime: l.Duration(EnvMaxLifetime, DefaultMaxLifetime),
	}
	var problems []error
	if v.MaxLifetime > DefaultMaxLifetime {
		problems = append(problems, errors.New(EnvMaxLifetime+" (at most 15m)"))
	}
	if path := l.Required(EnvKeyFile); path != "" {
		b, err := readFile(path)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s (cannot read %q)", EnvKeyFile, path))
		} else if v.Key, err = ParseRSAPublicKey(b); err != nil {
			problems = append(problems, fmt.Errorf("%s (want a PEM RSA public key of at least 2048 bits)", EnvKeyFile))
		}
	}
	return v, errors.Join(problems...)
}
