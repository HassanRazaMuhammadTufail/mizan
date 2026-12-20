// Package envelope encrypts personal data such as Emirates ID numbers with
// envelope encryption, and computes blind indexes to find a record by such a
// number without decrypting anything (ADR-007, data protection).
//
// # Envelope encryption
//
// Each value gets its own data key (DEK): a fresh 256-bit AES key from
// OpenBao's transit/datakey endpoint, which returns it in plaintext and
// wrapped by the key encryption key (KEK), the transit key customers-pii.
// The value is encrypted locally with AES-256-GCM and the plaintext DEK is
// dropped; only the wrapped DEK is stored, inside the envelope. To decrypt,
// transit unwraps the DEK. The KEK never leaves OpenBao and the customers
// service's token cannot read, export or rotate it
// (deploy/openbao/customers-pii-policy.hcl). OpenBao in dev mode stands in
// for an HSM or cloud KMS; nothing here proves HSM-grade key custody.
//
// There is no DEK cache: every Seal and Open is one call to OpenBao.
//
// # Envelope format, version 1
//
//	offset  size  field
//	0       1     format version, 0x01
//	1       2     length L of the wrapped DEK, big-endian, 1..1024
//	3       L     wrapped DEK as transit returns it, ASCII "vault:v<N>:<base64>";
//	              N is the KEK version that wrapped it
//	3+L     12    AES-GCM nonce, random
//	15+L    rest  AES-256-GCM ciphertext and 16-byte tag
//
// The additional authenticated data (AAD) is the format version and the
// value's Context (table, column, record id), each length-prefixed. A
// ciphertext copied to another row, column or table, or relabelled with
// another format version, fails to decrypt. The wrapped DEK is deliberately
// not in the AAD so that Rewrap can replace it without re-encrypting; a
// wrapped DEK swapped for another one unwraps to a different key, and GCM
// then fails.
//
// # Key rotation
//
// Rotating customers-pii (an operator action with the root token:
// bao write -f transit/keys/customers-pii/rotate) creates a new KEK
// version; OpenBao keeps the old versions, so old envelopes still decrypt.
// New envelopes are wrapped by the latest version. Rewrap moves an existing
// envelope's DEK to the latest version through transit/rewrap without
// touching the nonce or ciphertext, and without the plaintext DEK leaving
// OpenBao. Once every envelope is rewrapped, an operator may raise the key's
// min_decryption_version so old KEK versions can no longer be used.
// Rotating the KEK does not change the data keys or blind indexes.
//
// # Zeroing key material: what Go allows
//
// Plaintext DEKs and the response bodies that carried them are overwritten
// with zeros once used. This is best effort and narrower than it looks:
// crypto/aes keeps an expanded key schedule we cannot reach; the HTTP and
// TLS stacks keep their own buffers; the garbage collector may have copied a
// buffer before it was cleared; and nothing stops the OS from paging memory
// to disk. Decrypted values returned by Open are the caller's to clear. A
// process memory dump can still reveal keys and personal data in use.
package envelope

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
)

// Version is the envelope format version Seal writes.
const Version byte = 1

const (
	nonceSize     = 12
	tagSize       = 16
	maxWrapped    = 1024
	maxPlaintext  = 64 << 10
	maxContextLen = 255
	headerSize    = 1 + 2
)

// ErrOpen means an envelope did not decrypt: it was altered, it belongs to
// another context, or it is not an envelope. It never says which, and it
// never carries plaintext.
var ErrOpen = errors.New("envelope: cannot open")

// Context is what an envelope is bound to. All three fields are required.
// RecordID must be fixed for the record's lifetime (its primary key, not a
// value that may change).
type Context struct {
	Table    string
	Column   string
	RecordID string
}

func (c Context) validate() error {
	for _, f := range []struct{ name, v string }{
		{"table", c.Table}, {"column", c.Column}, {"record id", c.RecordID},
	} {
		if f.v == "" {
			return fmt.Errorf("envelope: context %s is empty", f.name)
		}
		if len(f.v) > maxContextLen {
			return fmt.Errorf("envelope: context %s is longer than %d bytes", f.name, maxContextLen)
		}
	}
	return nil
}

// aad is "mizan/envelope" || version || len(table) table || len(column)
// column || len(record id) record id, lengths one byte each.
func (c Context) aad(version byte) []byte {
	const label = "mizan/envelope"
	out := make([]byte, 0, len(label)+1+3+len(c.Table)+len(c.Column)+len(c.RecordID))
	out = append(out, label...)
	out = append(out, version)
	for _, f := range []string{c.Table, c.Column, c.RecordID} {
		out = append(out, byte(len(f))) //nolint:gosec // validate caps each field at maxContextLen (255)
		out = append(out, f...)
	}
	return out
}

// Cipher seals and opens envelopes with data keys from a KeyService.
type Cipher struct {
	keys KeyService
}

// New returns a Cipher over keys.
func New(keys KeyService) (*Cipher, error) {
	if keys == nil {
		return nil, errors.New("envelope: no key service")
	}
	return &Cipher{keys: keys}, nil
}

// Seal encrypts plaintext under a fresh data key, bound to c, and returns
// the envelope.
func (x *Cipher) Seal(ctx context.Context, c Context, plaintext []byte) ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if len(plaintext) == 0 {
		return nil, errors.New("envelope: nothing to encrypt")
	}
	if len(plaintext) > maxPlaintext {
		return nil, fmt.Errorf("envelope: value longer than %d bytes", maxPlaintext)
	}
	dek, wrapped, err := x.keys.DataKey(ctx)
	if err != nil {
		return nil, err
	}
	defer zero(dek)
	if len(wrapped) == 0 || len(wrapped) > maxWrapped {
		return nil, errors.New("envelope: key service returned an unusable wrapped key")
	}
	gcm, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, headerSize+len(wrapped)+nonceSize+len(plaintext)+tagSize)
	out = append(out, Version)
	out = binary.BigEndian.AppendUint16(out, uint16(len(wrapped))) //nolint:gosec // at most maxWrapped
	out = append(out, wrapped...)
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("envelope: nonce: %w", err)
	}
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plaintext, c.aad(Version)), nil
}

// Open decrypts an envelope sealed for c. Any envelope that was altered, or
// that was sealed for another context, returns an error wrapping ErrOpen; a
// failure to reach the key service returns its error instead. The caller
// should clear the returned plaintext when done with it.
func (x *Cipher) Open(ctx context.Context, c Context, env []byte) ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	p, err := parse(env)
	if err != nil {
		return nil, err
	}
	dek, err := x.keys.Unwrap(ctx, p.wrapped)
	if err != nil {
		var te *TransitError
		if errors.As(err, &te) && te.Status == 400 {
			// OpenBao refuses a wrapped key that was altered with 400.
			return nil, fmt.Errorf("%w: wrapped data key refused: %w", ErrOpen, err)
		}
		return nil, err
	}
	defer zero(dek)
	gcm, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, p.nonce, p.ciphertext, c.aad(p.version))
	if err != nil {
		return nil, fmt.Errorf("%w: authentication failed", ErrOpen)
	}
	return plain, nil
}

// Rewrap returns env with its data key re-wrapped under the KEK's latest
// version. The nonce and ciphertext are unchanged, so the envelope still
// opens for the same context.
func (x *Cipher) Rewrap(ctx context.Context, env []byte) ([]byte, error) {
	p, err := parse(env)
	if err != nil {
		return nil, err
	}
	wrapped, err := x.keys.Rewrap(ctx, p.wrapped)
	if err != nil {
		return nil, err
	}
	if len(wrapped) == 0 || len(wrapped) > maxWrapped {
		return nil, errors.New("envelope: key service returned an unusable wrapped key")
	}
	out := make([]byte, 0, headerSize+len(wrapped)+nonceSize+len(p.ciphertext))
	out = append(out, p.version)
	out = binary.BigEndian.AppendUint16(out, uint16(len(wrapped))) //nolint:gosec // at most maxWrapped
	out = append(out, wrapped...)
	out = append(out, p.nonce...)
	return append(out, p.ciphertext...), nil
}

// KeyVersion returns the KEK version that wrapped env's data key, so a
// rewrap job can find envelopes below the latest version.
func KeyVersion(env []byte) (int, error) {
	p, err := parse(env)
	if err != nil {
		return 0, err
	}
	return p.keyVersion, nil
}

type parsed struct {
	version    byte
	wrapped    string
	keyVersion int
	nonce      []byte
	ciphertext []byte
}

func parse(env []byte) (parsed, error) {
	if len(env) < headerSize {
		return parsed{}, fmt.Errorf("%w: too short", ErrOpen)
	}
	if env[0] != Version {
		return parsed{}, fmt.Errorf("%w: unknown format version %d", ErrOpen, env[0])
	}
	n := int(binary.BigEndian.Uint16(env[1:3]))
	if n == 0 || n > maxWrapped || len(env) < headerSize+n+nonceSize+tagSize {
		return parsed{}, fmt.Errorf("%w: malformed", ErrOpen)
	}
	rest := env[headerSize:]
	p := parsed{
		version:    env[0],
		wrapped:    string(rest[:n]),
		nonce:      rest[n : n+nonceSize],
		ciphertext: rest[n+nonceSize:],
	}
	v, err := parseVaultValue(p.wrapped)
	if err != nil {
		return parsed{}, fmt.Errorf("%w: wrapped data key: %w", ErrOpen, err)
	}
	p.keyVersion = v.version
	return p, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("envelope: data key is not 256 bits")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("envelope: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("envelope: %w", err)
	}
	return gcm, nil
}
