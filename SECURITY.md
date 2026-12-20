# Security

Mizan is a portfolio project, not a bank. It has no real customers and must
never hold real personal or payment data. Its security design is in
[ADR-007](docs/adr/007-security-baseline.md), including what a local project
cannot prove.

## Reporting a problem

If you find a security problem, please open a
[private security advisory](https://github.com/HassanRazaMuhammadTufail/mizan/security/advisories/new)
rather than a public issue. I aim to reply within a week.

## What CI checks on every push

- Static analysis, including gosec (`make lint`)
- Tests with the race detector (`make test`)
- Known vulnerabilities in reachable dependencies, with govulncheck (`make vuln`)
- Secrets anywhere in git history, with gitleaks (`make secrets-scan`)
- The ledger schema's rule tests against a real Postgres (`make schema-test`)
- The container image, built on a pinned distroless base and scanned with Trivy
  for fixable HIGH and CRITICAL vulnerabilities (`make image-scan`)
- A CycloneDX SBOM of the image, kept as a build artifact (`make sbom`)

Workflow actions and container images are pinned by digest, the workflow token
is read-only, and Dependabot proposes updates.
