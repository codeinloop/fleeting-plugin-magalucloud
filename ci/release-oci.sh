#!/usr/bin/env bash
set -euo pipefail

: "${CI_COMMIT_TAG:?must run in a tag pipeline}"
: "${CI_REGISTRY:?}" "${CI_REGISTRY_USER:?}" "${CI_REGISTRY_PASSWORD:?}" "${CI_REGISTRY_IMAGE:?}"
: "${FLEETING_ARTIFACT_VERSION:?}" "${COSIGN_VERSION:?}"

PATH="$(go env GOPATH)/bin:${PATH}"
export PATH

go install "gitlab.com/gitlab-org/fleeting/fleeting-artifact/cmd/fleeting-artifact@${FLEETING_ARTIFACT_VERSION}"
go install "github.com/sigstore/cosign/v2/cmd/cosign@${COSIGN_VERSION}"

fleeting-artifact login -username "${CI_REGISTRY_USER}" -password-stdin "${CI_REGISTRY}" <<<"${CI_REGISTRY_PASSWORD}"

if ! IMAGE_DIGEST="$(fleeting-artifact release "${CI_REGISTRY_IMAGE}:${CI_COMMIT_TAG#v}")"; then
  echo "fleeting-artifact release failed:" >&2
  echo "${IMAGE_DIGEST}" >&2
  exit 1
fi
IMAGE_DIGEST="$(tail -n 1 <<<"${IMAGE_DIGEST}")"
echo "Released ${IMAGE_DIGEST}"

cosign sign "${IMAGE_DIGEST}"
