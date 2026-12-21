# The ledger service's only rights in OpenBao: sign a day seal and verify a
# signature with the ledger-seal key. It cannot read, export, rotate or
# delete the key, and cannot use any other key or engine.
path "transit/sign/ledger-seal" {
  capabilities = ["update"]
}

path "transit/verify/ledger-seal" {
  capabilities = ["update"]
}
