#!/bin/bash

# Renders clusteraid's values with the real charts of a KubeAid release : KUBEAID_VERSION, or the
# one k8s-compatibility.yaml says this clusteraid is built against.

set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

KUBEAID_VERSION="${KUBEAID_VERSION:-$(sed -n 's/^  release: //p' pkg/compatibility/k8s-compatibility.yaml)}"

dir="$(mktemp -d)"
trap 'rm -rf "${dir}"' EXIT

echo "check-kubeaid-charts: downloading KubeAid ${KUBEAID_VERSION}"
curl -fsSL --retry 3 --max-time 300 -o "${dir}/kubeaid.tar.gz" \
    "https://github.com/Obmondo/KubeAid/archive/${KUBEAID_VERSION}.tar.gz"
mkdir "${dir}/kubeaid"
charts=()
for chart in kubeaid-addons keycloakx netbird gitea harbor nextcloud matomo traefik external-dns cert-manager graylog opensearch; do
    charts+=("*/argocd-helm-charts/${chart}/*")
done
tar -xzf "${dir}/kubeaid.tar.gz" -C "${dir}/kubeaid" --strip-components=1 --wildcards "${charts[@]}"

CLUSTERAID_TEST_KUBEAID_DIR="${dir}/kubeaid" go test -count=1 -run '^TestKubeAid(NetBirdChart|ChartsDatabaseRecovery|DrillDatabases|DrillAppCharts|DrillStartsKeycloak|AppDatabases|Dumps|DumpsByDefault|DumpsThatStayPlanned|MariaDBDumps)$' ./pkg/core/
