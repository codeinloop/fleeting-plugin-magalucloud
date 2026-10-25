#!/usr/bin/env bash
# Publishes dist/ as an OCI artifact to the project container registry (how
# GitLab Runner installs fleeting plugins, Runner 16.11 or later) and signs the
# digest keyless in the same job, while the registry login is valid.
# Tag pipelines only: fleeting-artifact always publishes and has no dry run.
set -euo pipefail

: "${CI_COMMIT_TAG:?must run in a tag pipeline}"
: "${CI_REGISTRY:?}" "${CI_REGISTRY_USER:?}" "${CI_REGISTRY_PASSWORD:?}" "${CI_REGISTRY_IMAGE:?}"
: "${FLEETING_ARTIFACT_VERSION:?}" "${COSIGN_VERSION:?}"

# go install writes to GOBIN or $(go env GOPATH)/bin, which is not on PATH.
PATH="$(go env GOPATH)/bin:${PATH}"
export PATH

go install "gitlab.com/gitlab-org/fleeting/fleeting-artifact/cmd/fleeting-artifact@${FLEETING_ARTIFACT_VERSION}"
go install "github.com/sigstore/cosign/v2/cmd/cosign@${COSIGN_VERSION}"

fleeting-artifact login -username "${CI_REGISTRY_USER}" -password-stdin "${CI_REGISTRY}" <<<"${CI_REGISTRY_PASSWORD}"

# The "v" prefix is stripped on purpose: the fleeting version parser needs a
# bare X.Y.Z OCI tag, otherwise the Runner cannot resolve the plugin.
# fleeting-artifact prints errors to stdout, so show the captured output when it
# fails instead of letting `set -e` hide it.
if ! IMAGE_DIGEST="$(fleeting-artifact release "${CI_REGISTRY_IMAGE}:${CI_COMMIT_TAG#v}")"; then
  echo "fleeting-artifact release failed:" >&2
  echo "${IMAGE_DIGEST}" >&2
  exit 1
fi
IMAGE_DIGEST="$(tail -n 1 <<<"${IMAGE_DIGEST}")"
echo "Released ${IMAGE_DIGEST}"

# Keyless signing with the pipeline's SIGSTORE_ID_TOKEN (COSIGN_YES=true).
cosign sign "${IMAGE_DIGEST}"
