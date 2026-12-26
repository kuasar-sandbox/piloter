#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
set -eu
cd "$(dirname "$0")/.."
mkdir -p bin/envtest
(
 cd bin/envtest
 curl --fail --retry 3 -LsS -o envtest.tgz https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-v1.34.1/envtest-v1.34.1-linux-amd64.tar.gz
 curl --fail --retry 3 -LsS -o route.yaml https://raw.githubusercontent.com/kubernetes-sigs/gateway-api/v1.7.0/config/crd/standard/gateway.networking.k8s.io_httproutes.yaml
 sha256sum -c <<'EOF'
c8500090806ed5ce4064eeeb2a5666476a5168c1f4ff0eadd54fe59b22c4baa7  envtest.tgz
ac4c1e0ad475793728a3c599cdac602cc658a633787a2fa568339e98aae93674  route.yaml
EOF
 tar xzf envtest.tgz
)
KUBEBUILDER_ASSETS="$PWD/bin/envtest/controller-tools/envtest" PILOT_GATEWAY_CRD="$PWD/bin/envtest/route.yaml" make integration
