#!/bin/bash

# Copyright 2026 The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Reads the kind and Kubernetes versions pinned for E2E tests in hack/e2e-k8s-versions.json.
# Source this file to use the functions below, or run it directly:
#   ./hack/lib/k8s-versions.sh kind-version
#   ./hack/lib/k8s-versions.sh kubectl-version [K8S_VERSION]
#   ./hack/lib/k8s-versions.sh node-image [K8S_VERSION]
# K8S_VERSION is a Kubernetes minor version such as v1.35; empty selects the latest one.

E2E_K8S_VERSIONS_FILE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/e2e-k8s-versions.json"

# Print the kind version used to create E2E clusters.
function e2e-kind-version {
  jq -er '.kind_version' "${E2E_K8S_VERSIONS_FILE}"
}

# Print the kubectl version to use against the given Kubernetes version.
function e2e-kubectl-version {
  e2e-k8s-version-field "${1:-}" kubectl
}

# Print the kind node image (pinned by digest) of the given Kubernetes version.
function e2e-node-image {
  e2e-k8s-version-field "${1:-}" node_image
}

function e2e-k8s-version-field {
  local minor="$1" field="$2"
  if ! command -v jq >/dev/null 2>&1; then
    echo "ERROR: jq is required to read ${E2E_K8S_VERSIONS_FILE}" >&2
    return 1
  fi
  if ! jq -er --arg minor "${minor}" --arg field "${field}" \
    '.versions[if $minor == "" then .latest else $minor end][$field] // empty' "${E2E_K8S_VERSIONS_FILE}"; then
    echo "ERROR: Kubernetes version '${minor}' is not defined in ${E2E_K8S_VERSIONS_FILE}" \
      "(available: $(jq -r '.versions | keys | join(", ")' "${E2E_K8S_VERSIONS_FILE}"))" >&2
    return 1
  fi
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  case "${1:-}" in
    kind-version)
      e2e-kind-version
      ;;
    kubectl-version)
      e2e-kubectl-version "${2:-}"
      ;;
    node-image)
      e2e-node-image "${2:-}"
      ;;
    *)
      echo "Usage: $0 {kind-version|kubectl-version [K8S_VERSION]|node-image [K8S_VERSION]}" >&2
      exit 1
      ;;
  esac
fi
