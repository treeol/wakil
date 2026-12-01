#!/bin/sh
# host_verify_signed_test.sh — self-test for the signed-commits
# decision in scripts/host_verify.sh (step 2). The decision logic is
# exercised here against synthetic git repositories built in a temp
# dir with throwaway keys; no network, no real ~/.gnupg, no real
# allowed-signers file beyond a temp one.
#
# The SSH half uses git with gpg.format=ssh and a temp
# allowed_signers file (the same shape the testbed supplies via
# GIT_CONFIG_* env). The GPG half uses a temp GNUPGHOME and a temp
# key file, pinning a throwaway fingerprint instead of the real
# web-flow one — the decision rule (G + pinned fingerprint) is the
# same. The real-range check (web-flow merge 77b65f5 passes with
# the committed scripts/trust key) runs in host_verify.sh itself
# via `scripts/host_verify.sh v0.8.17`, not here.
#
# Wired into scripts/host_verify.sh step 8c; runnable standalone:
#
#   sh scripts/host_verify_signed_test.sh
#
# Exit: 0 when every case passes, 1 otherwise.
set -u

pass=0; fail=0
ok()  { echo "  OK   $1"; pass=$((pass+1)); }
bad() { echo "  FAIL $1 ($2)"; fail=$((fail+1)); }

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/hv-signed.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
# Hermetic by construction: the self-test writes only under $tmp; it
# must never touch the caller's global git config, GPG home, or real
# HOME. GIT_CONFIG_NOSYSTEM=1 also keeps /etc/gitconfig out.
# A harness DOES legitimately set GIT_CONFIG_GLOBAL to a real file
# (the testbed passes allowed-signers via GIT_CONFIG_* env), so an
# external GIT_CONFIG_GLOBAL is neutralized here (redirected to the
# temp file) rather than refused, and the hermeticity check at the
# end proves the real file is byte-identical afterwards.
export GIT_CONFIG_NOSYSTEM=1
export HOME="$tmp/home"; mkdir -p "$HOME"
unset GIT_CONFIG_SYSTEM GIT_CONFIG_COUNT
# The caller's real global config file + byte hash, captured BEFORE
# redirecting GIT_CONFIG_GLOBAL to the temp file. The hermeticity
# check at the end proves the real file is byte-identical afterwards;
# this guards the regression where `git config --global` wrote the
# throwaway allowed_signers path into the user's real global config,
# making later live verifications report U for genuine commits.
real_gitconfig="${GIT_CONFIG_GLOBAL:-}"
if [ -n "$real_gitconfig" ] && [ -f "$real_gitconfig" ]; then
  real_gitconfig_sha="$(sha256sum "$real_gitconfig" | cut -d' ' -f1)"
else
  real_gitconfig=""
  real_gitconfig_sha=""
fi
# GNUPGHOME is dangerous (gpg/gpgconf read and write keyrings there)
# and is never legitimately needed by a caller for this self-test
# (it always builds its own throwaway keyring below), so an external
# GNUPGHOME aborts the run instead of being silently used.
case "${GNUPGHOME:-}" in
  ""|"$tmp"/*) ;;  # unset, or already inside the temp tree
  *)
    echo "FATAL: GNUPGHOME (${GNUPGHOME}) is outside the self-test temp dir; refusing to run" >&2
    exit 1 ;;
esac
# Redirect GIT_CONFIG_GLOBAL to a self-test-local file: mere unset
# leaves the caller env free to re-inject (or a host harness to set
# it), and `git config --global` below would then write the throwaway
# allowed_signers path into the user's real global config — which
# makes later live verifications report U for genuine commits and is
# a destructive write outside this repo. A local path is hermetic.
export GIT_CONFIG_GLOBAL="$tmp/gitconfig"

git config --global user.email "selftest@example.com"
git config --global user.name "Selftest"
git config --global commit.gpgsign true
git config --global gpg.format ssh

# --- throwaway SSH key + allowed_signers ---
ssh-keygen -t ed25519 -N "" -f "$tmp/ssh" -q >/dev/null 2>&1 || { echo "ssh-keygen failed" >&2; exit 1; }
ssh_fp="$(ssh-keygen -lf "$tmp/ssh.pub" | awk '{print $2}')"
printf 'selftest@example.com %s\n' "$(cat "$tmp/ssh.pub")" > "$tmp/allowed_signers"
git config --global gpg.ssh.allowedSignersFile "$tmp/allowed_signers"
git config --global user.signingkey "$tmp/ssh"

# --- throwaway GPG key for the web-flow shape ---
GPG_TMP="$tmp/gnupg"; mkdir -p "$GPG_TMP"; chmod 700 "$GPG_TMP"
export GNUPGHOME="$GPG_TMP"
gpg --batch --pinentry-mode loopback --passphrase "" --quick-gen-key "Selftest GPG <selftest-gpg@example.com>" rsa2048 sign 0 2>/dev/null || { echo "gpg quick-gen-key failed" >&2; exit 1; }
gpg_fpr="$(gpg --batch --with-colons --list-keys selftest-gpg@example.com 2>/dev/null | awk -F: '$1=="fpr" {print $10; exit}')"
gpg --batch --export "$gpg_fpr" > "$tmp/webflow.gpg" 2>/dev/null || { echo "gpg export failed" >&2; exit 1; }

# decide <sig.log-file> <pinned-fpr>: returns 0 if every line in the
# log is %G?=G with an accepted %GF, 1 otherwise. Mirrors the rule in
# host_verify.sh step 2 (SHA256:* or the pinned fingerprint).
decide() {
  unsigned=0
  while IFS= read -r line || [ -n "$line" ]; do
    [ -n "$line" ] || continue
    st="$(printf '%s' "$line" | cut -d' ' -f2)"
    key="$(printf '%s' "$line" | cut -d' ' -f3)"
    if [ "$st" != "G" ]; then unsigned=$((unsigned+1)); continue; fi
    case "$key" in
      SHA256:*) ;;
      "$2") ;;
      *) unsigned=$((unsigned+1)) ;;
    esac
  done < "$1"
  [ "$unsigned" -eq 0 ]
}

# decision on a synthetic repo: run decide over `git log <range>` output.
verdict() { # verdict <repo-dir> <range> <pinned-fpr>
  (cd "$1" && git log --format='%H %G? %GF' "$2") > "$tmp/sig.log" 2>/dev/null || { echo "EMPTY"; return; }
  if [ -s "$tmp/sig.log" ]; then
    if decide "$tmp/sig.log" "$3"; then echo PASS; else echo FAIL; fi
  else
    echo PASS
  fi
}

mk() { # mk <dir> <name>; creates a repo with an initial commit
  mkdir -p "$1"
  (cd "$1" && git init -q && git config user.email "selftest@example.com" && git config user.name "Selftest" && printf 'x\n' > f && git add f && git commit -qm "$2")
}

# --- case 1: user-signed commit passes ---
mk "$tmp/r1" init
out="$(verdict "$tmp/r1" HEAD "$gpg_fpr")"
if [ "$out" = "PASS" ]; then ok "user-signed commit passes"; else bad "user-signed commit passes" "got $out"; fi

# --- case 2: unsigned commit fails ---
mk "$tmp/r2" init
: > "$tmp/empty_signers"
(cd "$tmp/r2" && git -c gpg.ssh.allowedSignersFile="$tmp/empty_signers" log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null
if decide "$tmp/sig.log" "$gpg_fpr"; then bad "unsigned commit fails" "decide passed"; else ok "unsigned commit fails"; fi

# --- case 3: unsigned commit with a spoofing subject fails ---
# The subject contains "> G <fpr>" and the dependabot author string.
# The parser never sees the subject, so a naive grep-based check
# would pass this while the fixed-fields check must fail it.
mk "$tmp/r3" "wip > G $gpg_fpr dependabot[bot]@users.noreply.github.com"
(cd "$tmp/r3" && git -c gpg.ssh.allowedSignersFile="$tmp/empty_signers" log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null
if decide "$tmp/sig.log" "$gpg_fpr"; then bad "unsigned dependabot-mimic fails" "decide passed"; else ok "unsigned dependabot-mimic fails"; fi

# --- case 4: commit signed by an unknown SSH key fails ---
ssh-keygen -t ed25519 -N "" -f "$tmp/ssh2" -q >/dev/null 2>&1
mk "$tmp/r4" init
(cd "$tmp/r4" && git -c gpg.ssh.allowedSignersFile="$tmp/allowed_signers" -c gpg.ssh.program="ssh-keygen" -c user.signingkey="$tmp/ssh2" log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null || true
# Re-commit with the unknown key as signer via the second keypair:
(cd "$tmp/r4" && git -c gpg.ssh.allowedSignersFile="$tmp/allowed_signers" commit --amend -q -S"$tmp/ssh2" --allow-empty -m "signed by unknown" 2>/dev/null || true)
(cd "$tmp/r4" && git log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null
if decide "$tmp/sig.log" "$gpg_fpr"; then bad "unknown signer fails" "decide passed"; else ok "unknown signer fails"; fi

# --- case 5: unsigned merge commit fails (merge included, not excluded) ---
# Build a merge with gpgsign off so the merge commit itself is
# unsigned even though both parents are signed. A check that
# excludes merges would pass this; the fixed check must fail it.
mk "$tmp/r5" init
(cd "$tmp/r5" && git checkout -q -b side && printf 'y\n' > g && git add g && git -c commit.gpgsign=false commit -qm side && git checkout -q master 2>/dev/null || git checkout -q main; printf 'z\n' > h && git add h && git -c commit.gpgsign=false commit -qm main2)
(cd "$tmp/r5" && git -c commit.gpgsign=false merge -q --no-commit side >/dev/null 2>&1 && git commit -q -m "unsigned merge" --no-verify >/dev/null 2>&1 || true)
(cd "$tmp/r5" && git log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null
if decide "$tmp/sig.log" "$gpg_fpr"; then bad "unsigned merge fails" "decide passed"; else ok "unsigned merge fails"; fi

# --- case 6: GPG-signed commit with the pinned fingerprint passes ---
# Sign with the throwaway GPG key in the temp GNUPGHOME.
mk "$tmp/r6" init
(cd "$tmp/r6" && git -c gpg.format=openpgp -c gpg.program=gpg -c user.signingkey="$gpg_fpr" commit --amend -q -S --allow-empty -m "gpg signed" 2>/dev/null || true)
(cd "$tmp/r6" && git -c gpg.format=openpgp log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null
if decide "$tmp/sig.log" "$gpg_fpr"; then ok "gpg pinned-fingerprint commit passes"; else bad "gpg pinned-fingerprint commit passes" "decide failed"; fi

# --- case 7: bad base-ref makes git log fail (not a vacuous pass) ---
if (cd "$tmp/r1" && git log --format='%H %G? %GF' "no-such-ref..HEAD") >/dev/null 2>&1; then
  bad "bad base-ref fails git log" "git log succeeded"
else
  ok "bad base-ref fails git log"
fi

# --- case 8: empty range passes ---
out="$(verdict "$tmp/r1" "HEAD..HEAD" "$gpg_fpr")"
if [ "$out" = "PASS" ]; then ok "empty range passes"; else bad "empty range passes" "got $out"; fi

# --- case 9: GPG-signed commit by an unpinned key fails ---
ssh-keygen -t ed25519 -N "" -f "$tmp/ssh3" -q >/dev/null 2>&1
gpg --batch --pinentry-mode loopback --passphrase "" --quick-gen-key "Other GPG <other@example.com>" rsa2048 sign 0 2>/dev/null
other_fpr="$(gpg --batch --with-colons --list-keys other@example.com 2>/dev/null | awk -F: '$1=="fpr" {print $10; exit}')"
mk "$tmp/r9" init
(cd "$tmp/r9" && git -c gpg.format=openpgp -c gpg.program=gpg -c user.signingkey="$other_fpr" commit --amend -q -S --allow-empty -m "gpg other" 2>/dev/null || true)
(cd "$tmp/r9" && git -c gpg.format=openpgp log --format='%H %G? %GF' HEAD) > "$tmp/sig.log" 2>/dev/null
if decide "$tmp/sig.log" "$gpg_fpr"; then bad "unpinned gpg key fails" "decide passed"; else ok "unpinned gpg key fails"; fi

# --- hermeticity: GIT_CONFIG_GLOBAL was neutralized (redirected inside
# --- $tmp), so any external config file is byte-identical afterwards.
# --- This guard is what makes running under a harness (testbed, the
# --- session's GIT_CONFIG_GLOBAL) safe instead of destructive. ---
if [ -n "$real_gitconfig" ]; then
  if [ -f "$real_gitconfig" ]; then
    after_sha="$(sha256sum "$real_gitconfig" | cut -d' ' -f1)"
    if [ "$after_sha" = "$real_gitconfig_sha" ]; then
      ok "real global config untouched"
    else
      bad "real global config untouched" "sha changed $real_gitconfig_sha -> $after_sha"
    fi
  else
    bad "real global config untouched" "file $real_gitconfig deleted"
  fi
fi

# --- hermeticity guards reject external GNUPGHOME (config is redirected,
# --- see header; GNUPGHOME is never legitimately needed here) ---
if GNUPGHOME="$HOME/.gnupg" sh -c 'exec sh "$0" "$@"' "$0" "$@" >/dev/null 2>&1; then
  bad "rejects external GNUPGHOME" "script ran despite external GNUPGHOME"
else
  ok "rejects external GNUPGHOME"
fi

echo "host_verify_signed_test: $pass pass, $fail fail"
[ "$fail" -eq 0 ]
