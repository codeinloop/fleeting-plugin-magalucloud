#!/usr/bin/env bash
# Verifies the dist/<os>/<arch>/plugin layout read by fleeting-artifact.
# Read-only: nothing is published. Uses only tools present in the golang image.
set -euo pipefail

DIST_PATH="${DIST_PATH:-dist}"

for arch in amd64 arm64; do
  plugin="${DIST_PATH}/linux/${arch}/plugin"

  [ -f "${plugin}" ] || { echo "missing ${plugin}" >&2; exit 1; }
  [ -x "${plugin}" ] || { echo "${plugin} is not executable" >&2; exit 1; }

  info="$(go version -m "${plugin}")"
  grep -qE "[[:space:]]GOOS=linux$" <<<"${info}" ||
    { echo "${plugin}: go version -m does not report GOOS=linux" >&2; exit 1; }
  grep -qE "[[:space:]]GOARCH=${arch}$" <<<"${info}" ||
    { echo "${plugin}: go version -m does not report GOARCH=${arch}" >&2; exit 1; }
  echo "${plugin}: linux/${arch} OK"
done

# The amd64 binary runs on the CI runner: check that -ldflags -X reached it
# (D-016) through the version subcommand provided by plugin.Main.
expected="$(make -s print-version)"
output="$("${DIST_PATH}/linux/amd64/plugin" version)"
echo "${output}"
grep -qF "Version:      ${expected}" <<<"${output}" ||
  { echo "version output does not contain injected VERSION ${expected}" >&2; exit 1; }

echo "dist layout OK"
