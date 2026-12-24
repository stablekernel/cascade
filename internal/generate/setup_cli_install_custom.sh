#!/usr/bin/env bash
# Downloads, verifies, and installs the cascade CLI release archive from a
# NON-DEFAULT distribution source. This is the strict counterpart to install.sh:
# install.sh preserves the historical upstream behavior (including its
# documented sha256-only fallback); this script exists because a fork that owns
# its supply chain must never install an unverified binary, so every gate here
# is mandatory:
#
#   - CASCADE_CLI_SOURCE must be set and must NOT be the upstream default; the
#     caller (generator, setup-cli action, or the pin-reconcile companion)
#     validates the owner/repo shape before this runs, and this script re-checks
#     it so a forgotten env cannot silently fall back to upstream.
#   - Every download comes from the configured source repository only.
#   - The signature bundle must be present, the pinned cosign verifier must be
#     available (COSIGN_BIN, exported by the custom preamble as an absolute
#     path), and keyless verification must succeed. There is no sha256-only
#     fallback: a custom release without a verifiable signature aborts the
#     install.
#   - The certificate identity is anchored on the literal source repository:
#     the regexp-active characters of both the host and the slug are escaped,
#     so a lookalike name cannot verify against this release.
#
# Interface (kept stable for internal/setupcli's hermetic tests):
#   GH_TOKEN             token gh uses for the release downloads
#   TAG                  concrete release tag (already resolved, never "latest")
#   ARCHIVE_PATTERN      OS/arch archive glob, e.g. cascade_*_linux_amd64.tar.gz
#   CASCADE_INSTALL_DIR  install destination
#   CASCADE_CLI_SOURCE   owner/repo distribution the release installs from
#                        (required, non-default)
#   COSIGN_BIN           absolute path of the pinned, checksum-gated cosign
#                        the preamble installs; the ONLY verifier this script
#                        runs (an ambient PATH cosign is never trusted)
set -euo pipefail

INSTALL_DIR="${CASCADE_INSTALL_DIR:?CASCADE_INSTALL_DIR must name the install destination}"

# Distribution source: required and must be non-default. An unset or upstream
# value here means the caller wired the default install path to the wrong
# script; refusing is the fail-closed answer (the default installer is the only
# script allowed to install the upstream distribution).
SOURCE="${CASCADE_CLI_SOURCE:-}"
if [ -z "$SOURCE" ]; then
  echo "::error::CASCADE_CLI_SOURCE is required for the custom-source installer; refusing to install an unconfigured distribution."
  exit 1
fi
if [ "$SOURCE" = "stablekernel/cascade" ]; then
  echo "::error::CASCADE_CLI_SOURCE is the upstream distribution; the custom-source installer refuses to install it. Use the default installer."
  exit 1
fi

# The certificate identity is anchored on the literal host and source
# repository. Both the host's dots and the slug's dots are escaped, and the
# regexp is anchored at both ends, so only a signature from exactly
# https://github.com/<SOURCE>/ can verify (a dot would let a lookalike
# repository name verify against this release).
SOURCE_IDENTITY="^https://github\\.com/${SOURCE//./\\.}/"

# GitHub's API and release CDN occasionally answer a download for a release
# that exists with a spurious error: a 5xx, an HTML error page, or a "release
# not found" that succeeds on the very next call. An unguarded download turns
# one such blip into a failed install, so every gh call below runs through a
# small retry budget with exponential backoff (the same budget install.sh
# uses). Every failure is retried rather than classified: gh's error text does
# not reliably separate a transient fault from a permanent one, and a wrong
# classifier fails in the more damaging direction.
GH_MAX_ATTEMPTS="${CASCADE_GH_MAX_ATTEMPTS:-3}"
GH_RETRY_BASE_SLEEP="${CASCADE_GH_RETRY_BASE_SLEEP:-2}"

# Both knobs are validated before anything runs. A value that is not an integer
# makes the comparisons below error rather than compare, and an errored test is
# falsy, so the loop would never reach its stop condition: an unbounded retry
# with a doubling sleep, the exact failure the budget exists to prevent.
case "$GH_MAX_ATTEMPTS" in
  '' | *[!0-9]*)
    echo "::error::CASCADE_GH_MAX_ATTEMPTS must be a positive integer, got '$GH_MAX_ATTEMPTS'."
    exit 1
    ;;
esac
if [ "$GH_MAX_ATTEMPTS" -lt 1 ]; then
  echo "::error::CASCADE_GH_MAX_ATTEMPTS must be a positive integer, got '$GH_MAX_ATTEMPTS'."
  exit 1
fi
case "$GH_RETRY_BASE_SLEEP" in
  '' | *[!0-9]*)
    echo "::error::CASCADE_GH_RETRY_BASE_SLEEP must be a non-negative integer, got '$GH_RETRY_BASE_SLEEP'."
    exit 1
    ;;
esac

gh_retry() {
  local attempt=1
  local sleep_for="$GH_RETRY_BASE_SLEEP"
  local rc=0
  while :; do
    echo "gh $1 $2 (from $SOURCE, attempt $attempt/$GH_MAX_ATTEMPTS)"
    # rc is captured in the else branch on purpose: an if whose condition fails
    # and has no else exits 0, so reading $? after fi would lose gh's code.
    if gh "$@"; then
      return 0
    else
      rc=$?
    fi
    if [ "$attempt" -ge "$GH_MAX_ATTEMPTS" ]; then
      echo "gh $1 $2 failed after $attempt attempts (exit $rc)."
      return "$rc"
    fi
    echo "gh $1 $2 failed (attempt $attempt/$GH_MAX_ATTEMPTS); retrying in ${sleep_for}s..."
    if [ "$sleep_for" -gt 0 ]; then
      sleep "$sleep_for"
    fi
    attempt=$((attempt + 1))
    sleep_for=$((sleep_for * 2))
  done
}

echo "Downloading archive matching $ARCHIVE_PATTERN from release $TAG of $SOURCE..."
workdir=$(mktemp -d)
gh_retry release download "$TAG" \
  -R "$SOURCE" \
  -p "$ARCHIVE_PATTERN" \
  -D "$workdir"

# Integrity gate: every release publishes checksums.txt, and nothing is
# installed until the downloaded archive's sha256 matches it. A release
# without checksums.txt, an archive with no checksum entry, or a hash
# mismatch all abort the install.
gh_retry release download "$TAG" \
  -R "$SOURCE" \
  -p "checksums.txt" \
  -D "$workdir"

cd "$workdir"
shopt -s nullglob
archives=(cascade_*.tar.gz)
if [ "${#archives[@]}" -ne 1 ]; then
  echo "::error::Expected exactly one downloaded archive for $ARCHIVE_PATTERN, found ${#archives[@]}; refusing to install."
  exit 1
fi
ARCHIVE="${archives[0]}"
# The basename must be the exact cascade archive name: a correct digest under a
# different filename (e.g. a cosign bundle or a substituted artifact) must not
# satisfy this gate.
case "$ARCHIVE" in
  cascade_*.tar.gz) ;;
  *)
    echo "::error::Downloaded $ARCHIVE is not a cascade archive; refusing to install."
    exit 1
    ;;
esac
if ! awk -v f="$ARCHIVE" '$2 == f { print; ok = 1 } END { exit ok ? 0 : 1 }' checksums.txt > archive.sha256; then
  echo "::error::No checksum entry for $ARCHIVE in checksums.txt of release $TAG; refusing to install."
  exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum -c archive.sha256
else
  shasum -a 256 -c archive.sha256
fi

# Authenticity gate: MANDATORY for a custom distribution. The release must
# carry a Sigstore bundle (checksums.txt.bundle), a cosign binary must be
# available, and keyless verification against the source-anchored identity and
# the GitHub Actions OIDC issuer must succeed. Unlike install.sh there is no
# sha256-only fallback: an unverified binary never installs from a custom
# source.
if ! gh_retry release download "$TAG" -R "$SOURCE" -p "checksums.txt.bundle" -D .; then
  echo "::error::Release $TAG of $SOURCE has no checksums.txt.bundle; a custom distribution must publish a signature bundle. Refusing to install."
  exit 1
fi
# The verifier is the PINNED cosign the preamble installed, handed over by
# absolute path (COSIGN_BIN). A pre-existing cosign on PATH is never trusted:
# its bytes are unattested, and a hostile earlier entry would happily "verify"
# a compromised release. No PATH fallback exists.
if [ -z "${COSIGN_BIN:-}" ] || [ ! -x "$COSIGN_BIN" ]; then
  echo "::error::the pinned cosign verifier (COSIGN_BIN, exported by the custom preamble) is missing or not executable; a custom-source install requires signature verification with the pinned verifier and cannot fall back to sha256-only or to an ambient PATH cosign. Refusing to install."
  exit 1
fi
# cosign v2 needs --new-bundle-format to read the Sigstore bundle format that
# the release pipeline (cosign v3) emits; probe the flag so both major versions
# verify correctly.
NEW_BUNDLE_FLAG=""
COSIGN_HELP="$("$COSIGN_BIN" verify-blob --help 2>&1 || true)"
case "$COSIGN_HELP" in
  *--new-bundle-format*) NEW_BUNDLE_FLAG="--new-bundle-format=true" ;;
esac
"$COSIGN_BIN" verify-blob \
  --bundle=checksums.txt.bundle \
  --certificate-identity-regexp="$SOURCE_IDENTITY" \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  ${NEW_BUNDLE_FLAG:+"$NEW_BUNDLE_FLAG"} \
  checksums.txt
echo "cosign signature on checksums.txt verified (identity anchored on $SOURCE)."

tar -xzf "$ARCHIVE"
install -m 0755 cascade "$INSTALL_DIR/cascade"
cd /
rm -rf "$workdir"
