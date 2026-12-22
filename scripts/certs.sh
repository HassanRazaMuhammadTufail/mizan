#!/usr/bin/env bash
# Local CA and leaf certificates for development. openssl only.
# ECDSA P-256, SHA-256. CA valid 2 years, leaves 1 year.
# Output goes to .certs/ (git-ignored). Existing files are kept unless FORCE=1.
# Works with OpenSSL 3 and LibreSSL (macOS system openssl).
set -euo pipefail

OPENSSL="${OPENSSL:-openssl}"
DIR="${CERTS_DIR:-.certs}"
CA_DAYS=730
LEAF_DAYS=365
# otherbank is not a Mizan service: it is the second participant of the rail
# simulator (deploy/rail/participants.json), so that the smoke and the demo can
# send money to Mizan as another bank. No Mizan service accepts it.
SERVICES=(ledger customers payments cards aml product simulators prove onboarding console kafka api statements eod recon staffapi kafkaui otherbank)

umask 077
mkdir -p "$DIR"
chmod 700 "$DIR"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# keep FILE: true if FILE exists and FORCE is not set
keep() { [ -f "$1" ] && [ "${FORCE:-0}" != "1" ]; }

genkey() { "$OPENSSL" genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1" 2>/dev/null; chmod 600 "$1"; }

# A leaf signed by the CA. Args: name, CN, key usage ext, SAN (may be empty), EKU
leaf() {
  local name="$1" cn="$2" eku="$3" san="$4"
  if keep "$DIR/$name.crt" && keep "$DIR/$name.key"; then
    echo "certs: $name exists, skipped"; return
  fi
  genkey "$DIR/$name.key"
  {
    echo "basicConstraints = critical, CA:FALSE"
    echo "keyUsage = critical, digitalSignature"
    echo "extendedKeyUsage = $eku"
    echo "subjectKeyIdentifier = hash"
    echo "authorityKeyIdentifier = keyid"
    [ -n "$san" ] && echo "subjectAltName = $san"
  } > "$work/$name.ext"
  "$OPENSSL" req -new -key "$DIR/$name.key" -subj "/O=Mizan Dev/CN=$cn" -out "$work/$name.csr"
  "$OPENSSL" x509 -req -in "$work/$name.csr" -CA "$DIR/ca.crt" -CAkey "$DIR/ca.key" \
    -CAcreateserial -CAserial "$work/ca.srl" -days "$LEAF_DAYS" -sha256 \
    -extfile "$work/$name.ext" -out "$DIR/$name.crt" 2>/dev/null
  chmod 644 "$DIR/$name.crt"
  echo "certs: created $name"
}

# CA. Regenerating it invalidates every leaf, so FORCE rebuilds them all.
if keep "$DIR/ca.crt" && keep "$DIR/ca.key"; then
  echo "certs: ca exists, skipped"
else
  genkey "$DIR/ca.key"
  printf '%s\n' "basicConstraints = critical, CA:TRUE, pathlen:0" \
    "keyUsage = critical, keyCertSign, cRLSign" \
    "subjectKeyIdentifier = hash" > "$work/ca.ext"
  "$OPENSSL" req -new -key "$DIR/ca.key" -subj "/O=Mizan Dev/CN=Mizan Dev CA" -out "$work/ca.csr"
  "$OPENSSL" x509 -req -in "$work/ca.csr" -signkey "$DIR/ca.key" -days "$CA_DAYS" -sha256 \
    -extfile "$work/ca.ext" -out "$DIR/ca.crt" 2>/dev/null
  chmod 644 "$DIR/ca.crt"
  echo "certs: created ca"
  FORCE=1  # leaves signed by an old CA are no longer valid
fi

leaf postgres postgres serverAuth "DNS:postgres, DNS:localhost, IP:127.0.0.1"
for s in "${SERVICES[@]}"; do
  leaf "$s" "$s" "serverAuth, clientAuth" "DNS:$s, DNS:localhost"
done

# The edge (docs/runbooks/edge.md): server certificates only. Kong's proxy
# answers for api.localhost (customers) and staff.localhost (staff); upstream
# it presents the api, onboarding and console client certificates above.
leaf kong kong serverAuth "DNS:kong, DNS:localhost, DNS:api.localhost, DNS:staff.localhost, IP:127.0.0.1"
leaf keycloak keycloak serverAuth "DNS:keycloak, DNS:localhost, IP:127.0.0.1"
