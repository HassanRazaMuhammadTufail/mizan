# The card vault's detokenising side (internal/cards/tokens.Detokenizer):
# the one caller allowed to turn a token back into a card number, and the
# rewrap and reindex jobs (docs/design/card-tokens.md, "Who may detokenise").
#
#   cards-pan    unwrap a data key (detokenise, reindex) and rewrap one under
#                the key's latest version (rewrap)
#   cards-index  compute an HMAC-SHA256 (reindex after an index key rotation)
#
# It cannot create data keys, so it cannot tokenise. It cannot read, export,
# back up, rotate, configure or delete either key, and cannot use the
# customers or ledger keys or any other engine. Rotation is an operator
# action with the root token: bao write -f transit/keys/cards-pan/rotate

path "transit/decrypt/cards-pan" {
  capabilities = ["update"]
}

path "transit/rewrap/cards-pan" {
  capabilities = ["update"]
}

path "transit/hmac/cards-index/sha2-256" {
  capabilities = ["update"]
}
