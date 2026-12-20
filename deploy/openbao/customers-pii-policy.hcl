# The customers service's only rights in OpenBao (ADR-007, data protection):
#
#   customers-pii    get a fresh data key (plaintext and wrapped), unwrap a
#                    data key, and rewrap one under the key's latest version
#   customers-index  compute an HMAC-SHA256 for the blind index
#
# It cannot read, export, back up, rotate, configure or delete either key,
# cannot encrypt or decrypt arbitrary data with transit/encrypt, and cannot
# use the ledger-seal key or any other engine. Rotation is an operator action
# with the root token: bao write -f transit/keys/customers-pii/rotate

path "transit/datakey/plaintext/customers-pii" {
  capabilities = ["update"]
}

path "transit/decrypt/customers-pii" {
  capabilities = ["update"]
}

path "transit/rewrap/customers-pii" {
  capabilities = ["update"]
}

path "transit/hmac/customers-index/sha2-256" {
  capabilities = ["update"]
}
