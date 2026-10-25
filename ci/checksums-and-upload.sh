#!/usr/bin/env bash
# Writes SHA256SUMS for the release binaries, signs it keyless with cosign, and
# uploads binaries, checksums and signature bundle to the project generic
# package registry, so the GitLab release can link them. Tag pipelines only.
set -euo pipefail

: "${CI_COMMIT_TAG:?must run in a tag pipeline}"
: "${CI_API_V4_URL:?}" "${CI_PROJECT_ID:?}" "${CI_JOB_TOKEN:?}" "${COSIGN_VERSION:?}"

PATH="$(go env GOPATH)/bin:${PATH}"
export PATH
go install "github.com/sigstore/cosign/v2/cmd/cosign@${COSIGN_VERSION}"

NAME="fleeting-plugin-magalucloud"
BASE_URL="${CI_API_V4_URL}/projects/${CI_PROJECT_ID}/packages/generic/${NAME}/${CI_COMMIT_TAG}"

mkdir -p release
(cd out && sha256sum "${NAME}-linux-amd64" "${NAME}-linux-arm64") > release/SHA256SUMS
cat release/SHA256SUMS

# Keyless signing with the pipeline's SIGSTORE_ID_TOKEN (COSIGN_YES=true).
cosign sign-blob --bundle release/SHA256SUMS.bundle release/SHA256SUMS

for file in "out/${NAME}-linux-amd64" "out/${NAME}-linux-arm64" release/SHA256SUMS release/SHA256SUMS.bundle; do
  curl --fail --silent --show-error \
    --header "JOB-TOKEN: ${CI_JOB_TOKEN}" \
    --upload-file "${file}" \
    "${BASE_URL}/$(basename "${file}")"
done
