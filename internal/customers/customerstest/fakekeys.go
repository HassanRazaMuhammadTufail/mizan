package customerstest

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// FakeKeys stands in for OpenBao transit in tests: an envelope.KeyService
// whose key encryption key and an envelope.Hasher whose HMAC key live in
// memory, each with versions, so rotation can be simulated. Wrapped keys use
// transit's "vault:v<N>:<base64>" form and are really encrypted (AES-GCM),
// so a tampered wrapped key fails to unwrap. Not for production.
type FakeKeys struct {
	mu   sync.Mutex
	kek  map[int][]byte
	hmac map[int][]byte
	// Down makes every call fail, as if OpenBao were unreachable.
	Down bool
}

// ErrFakeDown is returned by every FakeKeys call while Down is set.
var ErrFakeDown = errors.New("fake transit: unavailable")

// NewFakeKeys returns FakeKeys with version 1 of each key.
func NewFakeKeys() *FakeKeys {
	f := &FakeKeys{kek: map[int][]byte{}, hmac: map[int][]byte{}}
	f.kek[1] = random(32)
	f.hmac[1] = random(32)
	return f
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// RotateIndexKey adds a new version of the HMAC key and returns it.
func (f *FakeKeys) RotateIndexKey() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := len(f.hmac) + 1
	f.hmac[v] = random(32)
	return v
}

func (f *FakeKeys) latest(m map[int][]byte) (int, []byte) {
	v := len(m)
	return v, m[v]
}

// DataKey implements envelope.KeyService.
func (f *FakeKeys) DataKey(context.Context) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Down {
		return nil, "", ErrFakeDown
	}
	v, kek := f.latest(f.kek)
	dek := random(32)
	wrapped, err := seal(kek, dek)
	if err != nil {
		return nil, "", err
	}
	return dek, fmt.Sprintf("vault:v%d:%s", v, base64.StdEncoding.EncodeToString(wrapped)), nil
}

// Unwrap implements envelope.KeyService.
func (f *FakeKeys) Unwrap(_ context.Context, wrapped string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Down {
		return nil, ErrFakeDown
	}
	v, data, err := parse(wrapped)
	if err != nil {
		return nil, err
	}
	kek, ok := f.kek[v]
	if !ok {
		return nil, errors.New("fake transit: unknown key version")
	}
	return open(kek, data)
}

// Rewrap implements envelope.KeyService.
func (f *FakeKeys) Rewrap(ctx context.Context, wrapped string) (string, error) {
	dek, err := f.Unwrap(ctx, wrapped)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v, kek := f.latest(f.kek)
	out, err := seal(kek, dek)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("vault:v%d:%s", v, base64.StdEncoding.EncodeToString(out)), nil
}

// HMAC implements envelope.Hasher.
func (f *FakeKeys) HMAC(_ context.Context, input []byte, keyVersion int) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Down {
		return 0, nil, ErrFakeDown
	}
	if keyVersion == 0 {
		keyVersion = len(f.hmac)
	}
	k, ok := f.hmac[keyVersion]
	if !ok {
		return 0, nil, errors.New("fake transit: unknown key version")
	}
	m := hmac.New(sha256.New, k)
	m.Write(input)
	return keyVersion, m.Sum(nil), nil
}

func seal(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := random(gcm.NonceSize())
	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func open(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(data) < gcm.NonceSize() {
		return nil, errors.New("fake transit: malformed wrapped key")
	}
	return gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
}

func parse(s string) (int, []byte, error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 || parts[0] != "vault" || !strings.HasPrefix(parts[1], "v") {
		return 0, nil, errors.New("fake transit: malformed wrapped key")
	}
	v, err := strconv.Atoi(parts[1][1:])
	if err != nil {
		return 0, nil, errors.New("fake transit: malformed wrapped key")
	}
	data, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return 0, nil, errors.New("fake transit: malformed wrapped key")
	}
	return v, data, nil
}
