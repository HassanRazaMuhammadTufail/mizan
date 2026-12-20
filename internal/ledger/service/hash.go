package service

import (
	"crypto/sha256"
	"fmt"

	"google.golang.org/protobuf/proto"
)

// requestHash is what the ledger stores to tell a replay from a reused key
// (ledger API decision 2): the SHA-256 of the request's deterministic
// protobuf encoding with idempotency_key cleared. Nothing else in a request
// varies between attempts; identity travels in metadata, not in the message.
func requestHash(req proto.Message) ([]byte, error) {
	c := proto.Clone(req)
	m := c.ProtoReflect()
	if fd := m.Descriptor().Fields().ByName("idempotency_key"); fd != nil {
		m.Clear(fd)
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}
