#!/usr/bin/env bash
# Re-record the VCR cassettes behind TestCoderAgent.
#
# The recorder runs in ModeRecordOnce: it replays whenever a cassette
# file exists and only talks to the provider when one is missing. So
# re-recording means deleting the cassette first — this script does
# that, records, then replays what it recorded to prove the result is
# usable.
#
# THIS SPENDS REAL MONEY. Each cassette is a full multi-turn tool-using
# conversation against a live model.
#
# When you need it: the request body has to match the recording, and the
# whole system prompt is part of that body. Editing a builtin skill's
# `name` or `description` (internal/skills/builtin/*/SKILL.md) changes
# the prompt for every request and invalidates all cassettes at once.
# The failure mode is not a clear mismatch error — the test falls
# through to a live call and hangs until it times out. A skill's body is
# not in the prompt, so editing that alone needs no re-recording.
#
# Usage:
#   scripts/record.sh              # re-record every cassette
#   scripts/record.sh update_a_file  # re-record one, by subtest name
#
# Environment:
#   ANGELA_TEST_RECORD_API_KEY   required, the key for the live provider
#   ANGELA_TEST_RECORD_BASE_URL  required, the gateway to send the live calls
#                                to, such as https://gw.example/openai/v1
#
# The cassettes always record the placeholder URL in recordedBaseURL, because
# replay matches on it. The test binary redirects the live calls underneath
# the recorder, so any gateway that speaks the same API works, no real
# gateway lands in the cassettes, and they still replay everywhere. The
# verification replay below runs without both variables, the way CI does, to
# prove it needs no network.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

readonly CASSETTES="internal/agent/testdata/TestCoderAgent"
readonly PKG="./internal/agent/"
filter="${1:-}"

if [[ -z "${ANGELA_TEST_RECORD_API_KEY:-}" ]]; then
  echo "ANGELA_TEST_RECORD_API_KEY is not set; recording would produce empty cassettes." >&2
  echo "Export it and re-run. It is read by openAICompatBuilder in internal/agent/common_test.go." >&2
  exit 1
fi

if [[ -z "${ANGELA_TEST_RECORD_BASE_URL:-}" ]]; then
  echo "ANGELA_TEST_RECORD_BASE_URL is not set; the cassettes record a placeholder URL that nothing listens on." >&2
  echo "Export the gateway to send the live calls to and re-run." >&2
  exit 1
fi

if [[ -n "$filter" ]]; then
  # An empty middle element matches every model directory.
  run="TestCoderAgent//${filter}"
  mapfile -t doomed < <(find "$CASSETTES" -name "*${filter}*.yaml")
else
  run="TestCoderAgent"
  mapfile -t doomed < <(find "$CASSETTES" -name '*.yaml')
fi

if [[ ${#doomed[@]} -eq 0 ]]; then
  echo "No cassettes matched ${filter:-<all>} under ${CASSETTES}." >&2
  exit 1
fi

echo "About to delete and re-record ${#doomed[@]} cassette(s) against the live provider:"
printf '  %s\n' "${doomed[@]}"
echo "Live calls go to ANGELA_TEST_RECORD_BASE_URL=${ANGELA_TEST_RECORD_BASE_URL}"
read -rp "Continue? [y/N] " reply
[[ "$reply" == [yY] ]] || { echo "Aborted; nothing was deleted."; exit 1; }

rm -f -- "${doomed[@]}"

echo "==> Recording (live calls, this is the slow part)"
go test -count=1 -timeout 1800s "$PKG" -run "$run"

echo "==> Replaying to verify the recording is usable"
env -u ANGELA_TEST_RECORD_BASE_URL -u ANGELA_TEST_RECORD_API_KEY go test -count=1 -timeout 300s "$PKG" -run "$run"

echo
echo "Done. Review the diff before committing:"
echo "  git diff --stat ${CASSETTES}"
