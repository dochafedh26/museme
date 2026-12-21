# Code signing

Release binaries are **not yet code-signed**. Until they are, Windows
SmartScreen will warn on first run ("Windows protected your PC" →
*More info* → *Run anyway*), and users must verify `SHA256SUMS` from the
release page before running Setup. This document records the options and
the ready-to-use plumbing so signing can be switched on the moment a
certificate exists — no code changes needed.

## Options

### 1. Azure Trusted Signing (recommended for an individual/small team)

- Microsoft's managed signing service; certificates are short-lived and
  issued per signing operation, identity validated by Microsoft.
- Requires an Azure subscription, identity validation (individual or
  organization), and eligibility in a supported country/region — check
  current availability before planning around it.
- Pricing is a low monthly subscription tier rather than a large upfront
  certificate cost; signatures chain to a Microsoft-trusted root, which
  historically earns SmartScreen reputation faster than a brand-new OV
  certificate.
- Signing runs through `signtool` with the Trusted Signing dlib, or the
  `azure/trusted-signing-action` GitHub Action. Private keys never leave
  Azure HSMs.

### 2. OV (Organization Validation) code-signing certificate

- Traditional CA-issued certificate (DigiCert, Sectigo, SSL.com, …).
  Since June 2023 all code-signing keys must live on FIPS hardware tokens
  or cloud HSMs — no plain `.pfx` on disk.
- Requires a registered organization (or sole proprietorship, CA
  dependent) and identity vetting; annual cost is typically a few hundred
  USD.
- SmartScreen reputation accrues per-certificate with download volume:
  early releases still warn until reputation builds.

### 3. EV (Extended Validation) certificate

- Stricter vetting, hardware token, higher cost. Historically granted
  immediate SmartScreen reputation; Microsoft has narrowed that advantage,
  so verify current policy before paying EV prices.

### Not an option

- Self-signed certificates: no SmartScreen benefit, trains users to click
  through warnings. MuseME will not ship self-signed binaries.
- Signing with someone else's certificate or a leaked key: never.

## Plumbing already in place

- `scripts/sign-release.ps1` — signs every `.exe` in `dist/` with
  `signtool`, RFC 3161 timestamping, then verifies each signature.
  Configure via environment variables:
  - `MUSEME_SIGN_THUMBPRINT` — certificate thumbprint in the local
    store (OV/EV token or imported cert), **or**
  - `MUSEME_SIGN_DLIB` + `MUSEME_SIGN_METADATA` — Azure Trusted
    Signing dlib + metadata JSON.
  - `MUSEME_TIMESTAMP_URL` — optional, defaults to DigiCert's RFC 3161
    server.
  The script refuses to run (exit 2, clear message) when no signing
  configuration is present, so CI never silently ships unsigned
  artifacts believing they are signed.
- `.github/workflows/release.yml` — a signing step gated on the
  `SIGNING_ENABLED` repository variable / secrets being present. With no
  secrets configured the step is skipped and the release is published
  unsigned, exactly as today.
- **Order matters**: sign first, *then* generate `SHA256SUMS` over the
  signed bytes. The auto-updater verifies the Setup exe against
  `SHA256SUMS`, so sums must cover the final signed artifacts.

## When a certificate arrives

1. Configure the secrets/variables above in the GitHub repo.
2. Tag a release; confirm the workflow logs `signtool verify` success.
3. Download the release on a clean Windows VM and confirm SmartScreen
   shows the publisher name (warning may persist until reputation builds).
4. Update README/SECURITY to state binaries are signed and by whom.
