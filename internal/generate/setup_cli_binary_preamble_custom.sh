#!/usr/bin/env bash
# Binary-mode preamble for the cascade setup-cli install, CUSTOM-SOURCE
# variant. The default-mode preamble (setup_cli_binary_preamble.sh) is the
# historical byte-for-byte script and hardcodes the upstream distribution; this
# variant exists so a nondefault cli_source resolves releases from, downloads
# against, and verifies signatures for the configured distribution — using the
# strict custom installer (setup_cli_install_custom.sh), which has no
# sha256-only fallback.
#
# The caller (the generator's binary-mode emission) writes the strict custom
# installer to disk and points CASCADE_INSTALL_SCRIPT at it; everything the
# caller controls arrives through the environment, never spliced into this
# script text:
#   GH_TOKEN               token gh uses for release and cosign downloads
#   CASCADE_CLI_VERSION    requested version ("latest" or a concrete tag)
#   CASCADE_CLI_SOURCE     owner/repo distribution (required, non-default;
#                          also anchors the cosign identity the custom
#                          installer verifies)
#   CASCADE_INSTALL_SCRIPT path to the custom install.sh the caller wrote
set -euo pipefail

# Distribution source for the latest listing below and for the custom
# installer's downloads and cosign identity. Required and non-default: the
# custom installer re-checks and refuses anything else.
SOURCE="${CASCADE_CLI_SOURCE:?CASCADE_CLI_SOURCE must name the non-default distribution for the custom-source installer}"

# cosign is pinned to an immutable release and gated against its published
# checksum, so a compromised or swapped cosign binary is rejected before it can
# run. Update both the version and the matching per-arch checksums together.
COSIGN_VERSION="v2.4.3"
COSIGN_SHA256_AMD64="caaad125acef1cb81d58dcdc454a1e429d09a750d1e9e2b3ed1aed8964454708"
COSIGN_SHA256_ARM64="bd0f9763bca54de88699c3656ade2f39c9a1c7a2916ff35601caf23a79be0629"

VERSION="${CASCADE_CLI_VERSION:-latest}"

# Resolve "latest" to the concrete release tag from the CONFIGURED source,
# matching the composite action and the pin-reconcile resolvers: pre-releases
# and drafts are excluded so a caller never installs an rc or dryrun build.
if [ "$VERSION" = "latest" ]; then
  TAG="$(gh release list -R "$SOURCE" -L 1 --exclude-pre-releases --exclude-drafts --json tagName -q '.[0].tagName')"
else
  TAG="$VERSION"
fi
if [ -z "${TAG:-}" ]; then
  echo "::error::could not resolve a cascade release tag from version '$VERSION'."
  exit 1
fi

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64) ARCH="amd64" ;;
  aarch64 | arm64) ARCH="arm64" ;;
esac
ARCHIVE_PATTERN="cascade_*_${OS}_${ARCH}.tar.gz"

# install_cosign fetches cosign by direct download and verifies its sha256
# against the pinned value before installing it, so binary mode pulls in no
# third-party action and never runs an unverified cosign. A checksum mismatch
# aborts (set -e on the -c check). The custom installer REQUIRES cosign (no
# sha256-only fallback), so a missing pin or failed download is a hard error
# here, not a tolerated skip: an unverified custom binary must never install.
# The verified copy is exported as COSIGN_BIN (absolute path) and the custom
# installer runs that exact file, so a hostile earlier PATH entry cannot stand
# in for the reviewed verifier.
install_cosign() {
  local expected="" dir asset
  case "$ARCH" in
    amd64) expected="$COSIGN_SHA256_AMD64" ;;
    arm64) expected="$COSIGN_SHA256_ARM64" ;;
  esac
  if [ "$OS" != "linux" ] || [ -z "$expected" ]; then
    echo "::error::no pinned cosign checksum for ${OS}/${ARCH}; the custom-source installer requires cosign and cannot fall back to sha256-only. Refusing to install."
    return 1
  fi
  # A pre-existing cosign on PATH is never trusted as the verifier: its
  # version and bytes are unattested, and a compromised verifier would
  # happily "verify" a compromised release. The pinned, checksum-gated copy
  # is always downloaded and installed, and the installer is handed its
  # ABSOLUTE path (COSIGN_BIN), so the signature check the custom installer
  # runs provably comes from the reviewed release regardless of PATH order.
  dir="$(mktemp -d)"
  asset="cosign-linux-${ARCH}"
  echo "Installing pinned cosign ${COSIGN_VERSION} (${asset})..."
  if ! curl -fsSL -o "$dir/cosign" "https://github.com/sigstore/cosign/releases/download/${COSIGN_VERSION}/${asset}"; then
    echo "::error::cosign download failed; the custom-source installer requires cosign and cannot fall back to sha256-only. Refusing to install."
    rm -rf "$dir"
    return 1
  fi
  echo "${expected}  ${dir}/cosign" >"$dir/cosign.sha256"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c "$dir/cosign.sha256"
  else
    shasum -a 256 -c "$dir/cosign.sha256"
  fi
  chmod +x "$dir/cosign"
  # Plain install (no sudo), matching install.sh: /usr/local/bin is writable by
  # the runner user on GitHub-hosted runners.
  install -m 0755 "$dir/cosign" /usr/local/bin/cosign
  # Export the verified copy by ABSOLUTE path: the custom installer's signature
  # gate must run this exact checksum-gated file, never whatever an earlier
  # PATH entry (a preinstalled cosign, a poisoned cache) would resolve. The
  # installed copy at the fixed path is byte-identical to the verified temp
  # copy, so publishing the path is safe; the temp dir goes away.
  COSIGN_BIN="/usr/local/bin/cosign"
  export COSIGN_BIN
  rm -rf "$dir"
}
install_cosign

INSTALL_SCRIPT="${CASCADE_INSTALL_SCRIPT:?CASCADE_INSTALL_SCRIPT must point at the custom install.sh written by the caller}"
TAG="$TAG" ARCHIVE_PATTERN="$ARCHIVE_PATTERN" CASCADE_CLI_SOURCE="$SOURCE" bash "$INSTALL_SCRIPT"
