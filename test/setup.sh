#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Run a fresh, local API server with an isolated data directory. No access to
# an existing cluster is required. Pass a built pilot-ctl as the first argument.
set -eu
umask 077
here=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
binary=$(realpath "${1:-$here/../bin/pilot-ctl}")
test -x "$binary" || { echo "build pilot-ctl first or supply its path" >&2; exit 1; }
if [ -n "${KUBEBUILDER_ASSETS:-}" ]; then
    export PATH="$(realpath "$KUBEBUILDER_ASSETS"):$PATH"
fi
if [ -n "${PILOT_GATEWAY_CRD:-}" ]; then
    export PILOT_GATEWAY_CRD="$(realpath "$PILOT_GATEWAY_CRD")"
fi
for cmd in kube-apiserver kubectl etcd openssl python3; do
    command -v "$cmd" >/dev/null || { echo "missing $cmd" >&2; exit 1; }
done
tmp=$(mktemp -d "${TMPDIR:-/tmp}/pilot-integration.XXXXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
cd "$tmp"
export KUBECONFIG="$PWD/client.cfg" NO_PROXY=127.0.0.1,localhost no_proxy=127.0.0.1,localhost
openssl req -x509 -nodes -newkey rsa:2048 -keyout ca.key -out ca.pem \
    -days 1 -subj /CN=pilot-integration >/dev/null 2>&1
for entry in operator client localhost; do
    case "$entry" in
        operator) subj=/CN=system:serviceaccount:pilot-system:pilot-operator ;;
        client) subj=/CN=pilot-client/O=system:masters ;;
        localhost) subj=/CN=localhost ;;
    esac
    openssl req -new -nodes -newkey rsa:2048 -keyout "$entry.key" \
        -out "$entry.csr" -subj "$subj" >/dev/null 2>&1
    printf 'subjectAltName=IP:127.0.0.1,DNS:localhost\n' > csr.ext
    openssl x509 -req -in "$entry.csr" -CA ca.pem -CAkey ca.key -CAcreateserial \
        -out "$entry.pem" -days 1 -extfile csr.ext >/dev/null 2>&1
done
openssl genrsa -out sa.key 2048 2>/dev/null
openssl rsa -in sa.key -pubout -out sa.pub 2>/dev/null
case "${PILOT_SUITE:-all}" in
    all) suites="integration rolling candidates ha retirement overlap route_removal budget data managed" ;;
    integration|rolling|candidates|ha|retirement|overlap|route_removal|budget|data|managed) suites=$PILOT_SUITE ;;
    *) echo "unknown PILOT_SUITE" >&2; exit 1 ;;
esac
for suite in $suites; do
    mkdir "$tmp/$suite"
    cp -- *.key *.pem *.pub "$tmp/$suite/"
    (cd "$tmp/$suite" && KUBECONFIG="$PWD/client.cfg" python3 -u "$here/$suite.py" "$binary")
done
