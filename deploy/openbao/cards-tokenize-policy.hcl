# The card vault's tokenising side (internal/cards/tokens.Tokenizer), held by
# the cards service's network edge (docs/design/card-tokens.md):
#
#   cards-pan    get a fresh data key (plaintext and wrapped) to seal a new
#                card number
#   cards-index  compute an HMAC-SHA256 for the blind index
#
# It cannot decrypt (unwrap) a data key, so it can never open an envelope it
# wrote. It cannot read, export, back up, rotate, configure or delete either
# key, cannot use transit/encrypt or transit/decrypt for arbitrary data, and
# cannot use the customers or ledger keys or any other engine.

path "transit/datakey/plaintext/cards-pan" {
  capabilities = ["update"]
}

path "transit/hmac/cards-index/sha2-256" {
  capabilities = ["update"]
}
