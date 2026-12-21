package tokens

import "context"

// NewRow is a card to insert.
type NewRow struct {
	Token        Token
	IndexVersion int
	IndexMAC     []byte
	Envelope     []byte
	KEKVersion   int
	First6       string
	Last4        string
	Length       int
}

// SealedRow is a stored envelope with its key versions, for detokenise,
// rewrap and reindex.
type SealedRow struct {
	Token        Token
	Envelope     []byte
	KEKVersion   int
	IndexVersion int
}

// TokenStore is what the tokenising side needs. Nothing in it returns an
// envelope.
type TokenStore interface {
	// IndexVersions lists the blind index key versions in use, ascending.
	IndexVersions(ctx context.Context) ([]int, error)
	// FindByIndex returns the token with that index, or ErrNotFound.
	FindByIndex(ctx context.Context, version int, mac []byte) (Token, error)
	// Insert adds r unless a row has the same index; then it returns that
	// row's token and false.
	Insert(ctx context.Context, r NewRow) (Token, bool, error)
	// Masked returns the truncated form, or ErrNotFound.
	Masked(ctx context.Context, t Token) (Masked, error)
}

// SecretStore is what the detokenising side needs.
type SecretStore interface {
	// Sealed returns the row's envelope and key versions, or ErrNotFound.
	Sealed(ctx context.Context, t Token) (SealedRow, error)
	// OldestKEK returns up to limit rows, lowest KEK version first.
	OldestKEK(ctx context.Context, limit int) ([]SealedRow, error)
	// OldestIndex returns up to limit rows, lowest index key version first.
	OldestIndex(ctx context.Context, limit int) ([]SealedRow, error)
	// ReplaceEnvelope swaps old for next if the row still holds old, else
	// returns ErrConflict.
	ReplaceEnvelope(ctx context.Context, t Token, old, next []byte, kekVersion int) error
	// SetIndex replaces the index if the row is still at oldVersion, else
	// returns ErrConflict.
	SetIndex(ctx context.Context, t Token, oldVersion, newVersion int, mac []byte) error
}
