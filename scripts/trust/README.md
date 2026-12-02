# scripts/trust — pinned public signing keys

Only public keys are stored here. Secrets must never be added.

## github-web-flow.gpg

GitHub's web-flow GPG key pair used to sign web-UI merges and
dependabot commits.

- Fetched from `https://github.com/web-flow.gpg`
  (sha256 `6e8af687f60cf3f403151c8fb1b26e95e6f9e424ca60cc8f3787bd4466a3ef84`
  of the downloaded file, 2483 bytes).
- Cross-checked with `gh api users/web-flow/gpg_keys`:
  key IDs `4AEE18F83AFDEB23` and `B5690EEEBB952194`.
- Full fingerprints (from `gpg --show-keys`):
  - `5DE3E0509C47EA3CF04A42D34AEE18F83AFDEB23` — created
    2017-08-16, expired 2024-01-16. Present in the file; NOT
    accepted (commits signed by it predate the pin and verify as
    expired).
  - `968479A1AFF927E37D1A566BB5690EEEBB952194` — created
    2024-01-16, no expiry. This is the pinned signer fingerprint
    accepted by `scripts/host_verify.sh` step 2.

## Out-of-band verification (required before merging)

`scripts/trust/github-web-flow.gpg` is read by the same branch it
verifies (the self-referential pair). Before merging a branch that
changes the trust anchor or the gate, verify the fingerprint
out-of-band against a trusted source:

- `https://github.com/web-flow.gpg` — sha256 of the file, above;
- `gh api users/web-flow/gpg_keys` — key IDs `4AEE18F83AFDEB23`
  and `B5690EEEBB952194`.

If either source disagrees with the key in this directory, do not
merge; report the discrepancy.
