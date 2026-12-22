#!/usr/bin/env bash
# Decide whether a completed Fleet E2E run promotes a final vX.Y.Z release, and
# if so, which version and commit. This is the decision core of the auto-promote
# workflow, extracted so it can be exercised in isolation with mock inputs.
#
# The decision is evidence-based, not inference-based: every input the script
# needs is passed explicitly by the calling workflow, and nothing is looked up
# or defaulted. A missing, stale, selective or inconsistent evidence set refuses
# promotion with an actionable reason; it never falls back to a partial signal
# such as a ref name, a tag listing or an assumed pre-selector artifact.
#
# Gates, in order:
#   1. conclusion gate     - only an explicit success fleet conclusion proceeds.
#   2. download gate       - the artifact download for THIS run must report
#                            success (the step outcome, not a conclusion guess).
#   3. run identity gate   - the triggering run id and attempt must be positive
#                            decimals and must match the evidence record.
#   4. evidence gate       - full-run.txt, version-under-test.txt and
#                            fleet-evidence.txt must exist as exact single-line
#                            regular files that agree with each other.
#   5. rc-only gate        - only a vX.Y.Z-rc.N version promotes (not -dryrun.N).
#   6. suffix strip        - the final version is the rc with -rc.N removed.
#
# Inputs (environment, all required unless noted):
#   CONCLUSION             - workflow_run.conclusion for the triggering fleet run.
#   FLEET_RUN_ID           - github.run_id of the triggering Fleet E2E run.
#   FLEET_RUN_ATTEMPT      - github.run_attempt of that run.
#   FLEET_ARTIFACT_OUTCOME - steps.<download>.outcome of the artifact download
#                            step for THIS run ("success" required).
#   FLEET_ARTIFACT_DIR     - directory the artifact was downloaded into, outside
#                            the checkout. Required: the script never falls back
#                            to the working directory, so evidence staged in a
#                            checkout can never decide a promotion.
#   The triggering workflow's ref and head fields are accepted but never used
#                            to infer the version: the candidate commit comes
#                            from the evidence and is re-verified against the
#                            rc tag by the promote job. An unrelated
#                            controller SHA is normal and never decides
#                            anything here.
#   GITHUB_OUTPUT          - file the resolved outputs are appended to.
#
# Evidence files (inside FLEET_ARTIFACT_DIR, each an exact single line):
#   full-run.txt           - the exact line "true" for a full (all repos) run.
#   version-under-test.txt - the exact version the fleet pinned every suite to.
#   fleet-evidence.txt     - "RUN_ID:RUN_ATTEMPT:VERSION:SHA:FULL" naming the
#                            run, attempt, version, peeled candidate commit and
#                            full-run intent this evidence describes.
#
# Outputs (appended to $GITHUB_OUTPUT):
#   promote        - "true" only when every gate passes, else "false".
#   reason         - a short machine-readable refusal reason on any refusal.
#   rc_version     - the resolved vX.Y.Z-rc.N (only when promote=true).
#   base_version   - the final vX.Y.Z to publish (only when promote=true).
#   candidate_sha  - the peeled 40-hex commit the fleet validated (only when
#                    promote=true); the promote job re-verifies it against the
#                    rc tag before exposing it to signing or publication.

set -euo pipefail

REASON=""

# The evidence directory is required, never defaulted: an unset directory must
# not silently promote off files that happen to sit in the working directory.
FLEET_ARTIFACT_DIR="${FLEET_ARTIFACT_DIR:-}"

# refuse prints the actionable reason to the workflow log and emits the
# no-promotion decision. No target outputs (rc_version, base_version,
# candidate_sha) are emitted on a refusal.
refuse() {
  echo "::notice::$1"
  echo "promote=false" >> "$GITHUB_OUTPUT"
  echo "reason=$2" >> "$GITHUB_OUTPUT"
  exit 0
}

CONCLUSION="${CONCLUSION:-}"
FLEET_RUN_ID="${FLEET_RUN_ID:-}"
FLEET_RUN_ATTEMPT="${FLEET_RUN_ATTEMPT:-}"
FLEET_ARTIFACT_OUTCOME="${FLEET_ARTIFACT_OUTCOME:-}"
# The triggering workflow's ref and SHA fields are accepted by the calling
# contract but deliberately unread: a ref name or a controller SHA never
# supplies the version or the candidate commit. Keep them out of the decision
# entirely.

# Gate 1: only an explicit success fleet conclusion proceeds. An unset
# conclusion is a missing required input, never a silent pass.
if [ -z "$CONCLUSION" ]; then
  refuse "Fleet conclusion was not provided; refusing to decide." "missing_conclusion"
fi
if [ "$CONCLUSION" != "success" ]; then
  refuse "Fleet conclusion was '$CONCLUSION', not success; nothing to promote." "fleet_not_success"
fi

# Gate 2: the artifact download for THIS run must report success. A failed,
# skipped or unreported download means the evidence below cannot be trusted to
# describe this run.
if [ -z "$FLEET_ARTIFACT_OUTCOME" ]; then
  refuse "Artifact download outcome was not provided; refusing to decide." "missing_artifact_outcome"
fi
if [ "$FLEET_ARTIFACT_OUTCOME" != "success" ]; then
  refuse "Artifact download outcome was '$FLEET_ARTIFACT_OUTCOME', not success; the evidence for this run is unavailable. Recover by rerunning the full fleet to produce fresh complete evidence." "artifact_download_${FLEET_ARTIFACT_OUTCOME}"
fi

# Gate 2b: the evidence directory must be explicit and exist. Reading the
# working directory would let whatever sits beside the script decide a
# promotion; a wrong directory means the evidence for this run is unavailable.
if [ -z "$FLEET_ARTIFACT_DIR" ]; then
  refuse "FLEET_ARTIFACT_DIR was not provided; refusing to read evidence from the working directory." "missing_artifact_dir"
fi
if [ ! -d "$FLEET_ARTIFACT_DIR" ]; then
  refuse "FLEET_ARTIFACT_DIR '$FLEET_ARTIFACT_DIR' is not a directory; the evidence for this run is unavailable." "invalid_artifact_dir"
fi

# Gate 3: the triggering run identity must be a positive decimal pair and must
# match the evidence record byte for byte.
for name in FLEET_RUN_ID FLEET_RUN_ATTEMPT; do
  value="${!name:-}"
  if [ -z "$value" ] || ! printf '%s' "$value" | grep -Eq '^[1-9][0-9]*$'; then
    refuse "$name was '$value'; expected a positive decimal run coordinate." "invalid_${name}"
  fi
done

# read_exact_file validates one evidence file and sets FILE_CONTENT to its
# exact single-line content (returns 0), or sets REASON and returns 1. It must
# be called from the parent shell, never inside command substitution: a
# substitution would trap both the refusal exit and the REASON assignment, and
# the script would keep deciding past a refusal. It never calls refuse.
# A failed byte/line count is a refusal, never an empty value compared as a
# number: with errexit disabled inside a || chain, a failing wc would
# otherwise fall through to an integer comparison on an empty string and,
# under a broken environment, still let the decision proceed.
FILE_CONTENT=""
read_exact_file() {
  local name="$1" file="$2" lines bytes content
  FILE_CONTENT=""
  if [ ! -f "$file" ] || [ -L "$file" ]; then
    REASON="missing_${name}"
    return 1
  fi
  if [ ! -s "$file" ]; then
    REASON="empty_${name}"
    return 1
  fi
  # Counts are captured, stripped of surrounding spaces, validated as
  # canonical decimals and compared as text, never as integers: a garbage,
  # failed or absurdly large counter must refuse, not error or overflow its
  # way into a promotion. Byte count equal to content length rejects
  # embedded newlines and CR endings; a mismatch means the content is not
  # the exact single line the contract requires.
  local lines bytes
  lines=$(wc -l < "$file") || { REASON="unreadable_${name}"; return 1; }
  bytes=$(wc -c < "$file") || { REASON="unreadable_${name}"; return 1; }
  lines=$(printf '%s' "$lines" | tr -d ' ') || { REASON="unreadable_${name}"; return 1; }
  bytes=$(printf '%s' "$bytes" | tr -d ' ') || { REASON="unreadable_${name}"; return 1; }
  case "$lines" in ''|*[!0-9]*) REASON="unreadable_${name}"; return 1 ;; esac
  case "$bytes" in ''|*[!0-9]*) REASON="unreadable_${name}"; return 1 ;; esac
  content=$(cat "$file") || { REASON="unreadable_${name}"; return 1; }
  # Exactly one line with no trailing newline: 0 newlines, byte count equal
  # to the content length. Both checks are exact text equality so an
  # oversized or padded counter fails closed instead of erroring into a
  # promotion.
  if [ "$lines" != "0" ] || [ "${#content}" != "$bytes" ]; then
    REASON="malformed_${name}"
    return 1
  fi
  FILE_CONTENT="$content"
}

# require_exact_file wraps read_exact_file with the refusal path. It runs the
# reader in the parent shell so a rejected file reaches refuse() with a real
# exit: exactly one decision is ever emitted, naming the rejected file and
# pointing the operator at the recovery action.
require_exact_file() {
  read_exact_file "$1" "$2" || refuse "Evidence file '$1' was rejected (${REASON}); this run's coverage is unknown. Recover by rerunning the full fleet to produce fresh complete evidence; a rerun reusing stale or partial evidence cannot promote." "$REASON"
}

require_exact_file "full-run.txt" "$FLEET_ARTIFACT_DIR/full-run.txt"
FULL_RUN="$FILE_CONTENT"
require_exact_file "version-under-test.txt" "$FLEET_ARTIFACT_DIR/version-under-test.txt"
RC="$FILE_CONTENT"
require_exact_file "fleet-evidence.txt" "$FLEET_ARTIFACT_DIR/fleet-evidence.txt"
EVIDENCE="$FILE_CONTENT"

# Gate 4b: the full-run marker must assert full coverage literally. Any other
# value, including extra whitespace, is a refusal.
if [ "$FULL_RUN" != "true" ]; then
  refuse "Fleet run was not a full (all repos) validation (full-run.txt='$FULL_RUN'); refusing promotion." "not_full_run"
fi

# Gate 4c: the evidence record must be RUN_ID:RUN_ATTEMPT:VERSION:SHA:FULL with
# the exact coordinates of THIS triggering run, the version the suites were
# pinned to (rc or dryrun shape: a dryrun record is decided by the rc-only gate
# below, not misread as malformed here), a lowercase 40-hex peeled candidate
# commit and the literal full-run intent.
if ! printf '%s' "$EVIDENCE" | grep -Eq "^[1-9][0-9]*:[1-9][0-9]*:v[0-9]+\.[0-9]+\.[0-9]+-(rc|dryrun)\.[0-9]+:[0-9a-f]{40}:(true|false)$"; then
  refuse "Evidence record '$EVIDENCE' is not RUN_ID:RUN_ATTEMPT:VERSION:SHA:FULL with a positive decimal run id and attempt, a vX.Y.Z-rc.N or vX.Y.Z-dryrun.N version, a 40-hex commit and a full-run flag." "malformed_fleet_evidence.txt"
fi

EVID_ID="${EVIDENCE%%:*}"
EVID_REST="${EVIDENCE#*:}"
EVID_ATTEMPT="${EVID_REST%%:*}"
EVID_REST="${EVID_REST#*:}"
EVID_RC="${EVID_REST%%:*}"
EVID_REST="${EVID_REST#*:}"
EVID_SHA="${EVID_REST%%:*}"
EVID_FULL="${EVID_REST#*:}"

if [ "$EVID_ID" != "$FLEET_RUN_ID" ] || [ "$EVID_ATTEMPT" != "$FLEET_RUN_ATTEMPT" ]; then
  refuse "Evidence names fleet run $EVID_ID attempt $EVID_ATTEMPT; this run is $FLEET_RUN_ID attempt $FLEET_RUN_ATTEMPT. A rerun reusing another attempt's evidence cannot promote." "evidence_run_mismatch"
fi
if [ "$EVID_RC" != "$RC" ]; then
  refuse "Evidence names version '$EVID_RC' but the suites were pinned to '$RC'; the record is inconsistent." "evidence_version_mismatch"
fi
if [ "$EVID_FULL" != "true" ]; then
  refuse "Evidence records a selective run; refusing promotion." "evidence_not_full_run"
fi

# Gate 5: only an rc tag of shape vX.Y.Z-rc.N promotes. Anything else (a non-rc
# fleet dispatch, a -dryrun.N tag, an empty resolve) is a clean no-op.
if ! printf '%s' "$RC" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+-rc\.[0-9]+$'; then
  refuse "Fleet run was not for a vX.Y.Z-rc.N tag (got '${RC:-<empty>}'); nothing to promote." "not_rc_version"
fi

# Gate 6: strip the -rc.N suffix to get the final release version.
BASE="${RC%-rc.*}"

{
  echo "promote=true"
  echo "rc_version=$RC"
  echo "base_version=$BASE"
  echo "candidate_sha=$EVID_SHA"
} >> "$GITHUB_OUTPUT"
echo "::notice::Green full fleet for $RC at $EVID_SHA -> promoting final $BASE"
