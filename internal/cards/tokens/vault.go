package tokens

import (
	"context"
	"errors"
	"log/slog"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// Transit keys, as deploy/openbao/init.sh creates them.
const (
	PANKey   = "cards-pan"
	IndexKey = "cards-index"
)

// Envelope context: every envelope is bound to its row's token.
const (
	envTable  = "card_tokens"
	envColumn = "pan_envelope"
)

func envContext(t Token) envelope.Context {
	return envelope.Context{Table: envTable, Column: envColumn, RecordID: string(t)}
}

// Config is shared by both sides of the vault.
type Config struct {
	// BINs are the accepted issuer prefixes, 6 to 8 digits each; default
	// DefaultBIN only.
	BINs []string
	// Logger gets one line per operation, with the token and outcome only;
	// never the number, its index or its envelope. Default: discard.
	Logger *slog.Logger
}

func (c Config) build() ([]string, *slog.Logger, error) {
	bins, err := validBINs(c.BINs)
	if err != nil {
		return nil, nil, err
	}
	log := c.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	return bins, log.With(slog.String("component", "card-vault")), nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Tokenizer turns card numbers into tokens. It runs at the cards service's
// network edge, the one place a number arrives (ISO 8583 field 2). It can
// create envelopes but has no way to open one: its OpenBao token has no
// decrypt right (cards-tokenize policy) and its database role cannot select
// the envelope column.
type Tokenizer struct {
	cipher *envelope.Cipher
	index  envelope.Hasher
	store  TokenStore
	bins   []string
	log    *slog.Logger
}

// NewTokenizer builds a Tokenizer. keys must wrap data keys with cards-pan
// and index must hash with cards-index (an envelope.Transit with PIIKey
// PANKey and IndexKey IndexKey does both).
func NewTokenizer(keys envelope.KeyService, index envelope.Hasher, store TokenStore, cfg Config) (*Tokenizer, error) {
	if index == nil || store == nil {
		return nil, errors.New("tokens: missing index hasher or store")
	}
	c, err := envelope.New(keys)
	if err != nil {
		return nil, err
	}
	bins, log, err := cfg.build()
	if err != nil {
		return nil, err
	}
	return &Tokenizer{cipher: c, index: index, store: store, bins: bins, log: log}, nil
}

// Result is the outcome of Tokenize.
type Result struct {
	Token   Token
	Created bool // false: the number already had this token
}

// Tokenize returns the card number's token, creating it on first sight.
// Tokens are per number: the same number always gives the same token (see
// docs/design/card-tokens.md). The expiry is sealed with the number on
// creation; presenting a known number with another expiry does not change
// what is stored (the tokenizer cannot read it) and returns the existing
// token.
func (t *Tokenizer) Tokenize(ctx context.Context, pan iso8583.PAN, expiry iso8583.Expiry) (Result, error) {
	p, e := pan.Reveal(), expiry.Reveal()
	if err := checkPAN(p, t.bins); err != nil {
		t.log.WarnContext(ctx, "tokenise refused", slog.String("reason", err.Error()))
		return Result{}, err
	}
	if err := checkExpiry(e); err != nil {
		t.log.WarnContext(ctx, "tokenise refused", slog.String("reason", err.Error()))
		return Result{}, err
	}
	version, mac, existing, err := t.lookup(ctx, p)
	if err != nil {
		return Result{}, err
	}
	if existing != "" {
		t.log.InfoContext(ctx, "card tokenised", slog.String("token", string(existing)), slog.Bool("created", false))
		return Result{Token: existing}, nil
	}
	tok, err := newToken()
	if err != nil {
		return Result{}, err
	}
	plain := payload(p, e)
	defer zero(plain)
	env, err := t.cipher.Seal(ctx, envContext(tok), plain)
	if err != nil {
		return Result{}, err
	}
	kv, err := envelope.KeyVersion(env)
	if err != nil {
		return Result{}, err
	}
	got, created, err := t.store.Insert(ctx, NewRow{
		Token: tok, IndexVersion: version, IndexMAC: mac, Envelope: env, KEKVersion: kv,
		First6: p[:6], Last4: p[len(p)-4:], Length: len(p),
	})
	if err != nil {
		return Result{}, err
	}
	t.log.InfoContext(ctx, "card tokenised", slog.String("token", string(got)), slog.Bool("created", created))
	return Result{Token: got, Created: created}, nil
}

// Lookup returns the token of a number that was tokenised before, or
// ErrNotFound. It never creates one: an authorisation for a number Mizan did
// not issue is declined, not tokenised.
func (t *Tokenizer) Lookup(ctx context.Context, pan iso8583.PAN) (Token, error) {
	p := pan.Reveal()
	if err := checkPAN(p, t.bins); err != nil {
		t.log.WarnContext(ctx, "lookup refused", slog.String("reason", err.Error()))
		return "", err
	}
	_, _, existing, err := t.lookup(ctx, p)
	if err != nil {
		return "", err
	}
	if existing == "" {
		t.log.InfoContext(ctx, "lookup: no such card")
		return "", ErrNotFound
	}
	return existing, nil
}

// lookup computes the index under the latest key version and searches it,
// then under every other version still in use (an index key rotation being
// backfilled by Reindex).
func (t *Tokenizer) lookup(ctx context.Context, pan string) (int, []byte, Token, error) {
	in := indexInput(pan)
	defer zero(in)
	version, mac, err := t.index.HMAC(ctx, in, 0)
	if err != nil {
		return 0, nil, "", err
	}
	tok, err := t.store.FindByIndex(ctx, version, mac)
	switch {
	case err == nil:
		return version, mac, tok, nil
	case !errors.Is(err, ErrNotFound):
		return 0, nil, "", err
	}
	versions, err := t.store.IndexVersions(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	for _, v := range versions {
		if v == version {
			continue
		}
		_, m, err := t.index.HMAC(ctx, in, v)
		if err != nil {
			return 0, nil, "", err
		}
		tok, err := t.store.FindByIndex(ctx, v, m)
		switch {
		case err == nil:
			return version, mac, tok, nil
		case !errors.Is(err, ErrNotFound):
			return 0, nil, "", err
		}
	}
	return version, mac, "", nil
}

// Masked returns the truncated form of a token's number.
func (t *Tokenizer) Masked(ctx context.Context, tok Token) (Masked, error) {
	if _, err := ParseToken(string(tok)); err != nil {
		return Masked{}, err
	}
	return t.store.Masked(ctx, tok)
}

// Detokenizer turns a token back into the number, and runs the key
// rotation jobs. Only a caller that must put a number on the wire may hold
// one (docs/design/card-tokens.md, "Who may detokenise"); its OpenBao token
// has the cards-detokenize policy and its database role is the only one that
// can select an envelope.
type Detokenizer struct {
	cipher *envelope.Cipher
	index  envelope.Hasher
	store  SecretStore
	log    *slog.Logger
}

// NewDetokenizer builds a Detokenizer. index is used by Reindex only.
func NewDetokenizer(keys envelope.KeyService, index envelope.Hasher, store SecretStore, cfg Config) (*Detokenizer, error) {
	if index == nil || store == nil {
		return nil, errors.New("tokens: missing index hasher or store")
	}
	c, err := envelope.New(keys)
	if err != nil {
		return nil, err
	}
	_, log, err := cfg.build()
	if err != nil {
		return nil, err
	}
	return &Detokenizer{cipher: c, index: index, store: store, log: log}, nil
}

// Detokenize returns the card behind tok. An envelope that was altered, or
// copied from another row, returns an error wrapping envelope.ErrOpen.
func (d *Detokenizer) Detokenize(ctx context.Context, tok Token) (Card, error) {
	if _, err := ParseToken(string(tok)); err != nil {
		return Card{}, err
	}
	row, err := d.store.Sealed(ctx, tok)
	if err != nil {
		return Card{}, err
	}
	card, err := d.open(ctx, row)
	if err != nil {
		d.log.WarnContext(ctx, "detokenise failed", slog.String("token", string(tok)))
		return Card{}, err
	}
	d.log.InfoContext(ctx, "card detokenised", slog.String("token", string(tok)))
	return card, nil
}

func (d *Detokenizer) open(ctx context.Context, row SealedRow) (Card, error) {
	plain, err := d.cipher.Open(ctx, envContext(row.Token), row.Envelope)
	if err != nil {
		return Card{}, err
	}
	defer zero(plain)
	return parsePayload(plain)
}

// Rewrap moves up to limit envelopes whose data key is wrapped by an older
// cards-pan version to the latest version, without decrypting the number
// (transit rewrap; nonce and ciphertext unchanged). It returns how many rows
// it changed; run it until it returns 0. The latest version is learnt from
// transit's answer, since the vault may not read the key.
func (d *Detokenizer) Rewrap(ctx context.Context, limit int) (int, error) {
	rows, err := d.store.OldestKEK(ctx, limit)
	if err != nil {
		return 0, err
	}
	latest, n := 0, 0
	for _, r := range rows {
		if latest > 0 && r.KEKVersion >= latest {
			break // ordered by version: the rest are current
		}
		env, err := d.cipher.Rewrap(ctx, r.Envelope)
		if err != nil {
			return n, err
		}
		v, err := envelope.KeyVersion(env)
		if err != nil {
			return n, err
		}
		if v > latest {
			latest = v
		}
		if v == r.KEKVersion {
			break // already at the latest version, and so is every later row
		}
		if err := d.store.ReplaceEnvelope(ctx, r.Token, r.Envelope, env, v); err != nil {
			return n, err
		}
		n++
	}
	d.log.InfoContext(ctx, "rewrap pass", slog.Int("rewrapped", n), slog.Int("kek_version", latest))
	return n, nil
}

// Reindex moves up to limit rows whose blind index was computed under an
// older cards-index version to the latest one. It must decrypt each number
// to do so. It returns how many rows it changed; run it until it returns 0,
// after rotating cards-index.
func (d *Detokenizer) Reindex(ctx context.Context, limit int) (int, error) {
	rows, err := d.store.OldestIndex(ctx, limit)
	if err != nil {
		return 0, err
	}
	latest, n := 0, 0
	for _, r := range rows {
		if latest > 0 && r.IndexVersion >= latest {
			break
		}
		card, err := d.open(ctx, r)
		if err != nil {
			return n, err
		}
		in := indexInput(card.PAN.Reveal())
		v, mac, err := d.index.HMAC(ctx, in, 0)
		zero(in)
		if err != nil {
			return n, err
		}
		if v > latest {
			latest = v
		}
		if v == r.IndexVersion {
			break
		}
		if err := d.store.SetIndex(ctx, r.Token, r.IndexVersion, v, mac); err != nil {
			return n, err
		}
		n++
	}
	d.log.InfoContext(ctx, "reindex pass", slog.Int("reindexed", n), slog.Int("index_version", latest))
	return n, nil
}
