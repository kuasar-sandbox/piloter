#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
set -eu
cd "$(dirname "$0")"
: "${PILOT_IMAGE:?set PILOT_IMAGE to the pilot-ctl OCI image}"
: "${WORKER_IMAGE:?set WORKER_IMAGE to the compatible CRI-enabled node-infra image}"
ns=${PILOT_NAMESPACE:-research}
case "$ns" in ''|*[!a-z0-9-]*|pilot-system|kube-*|default) echo "Use a dedicated managed namespace" >&2; exit 1;; esac
if existing=$(kubectl -n pilot-system get deployment pilot-operator --ignore-not-found -o 'jsonpath={.spec.template.spec.containers[0].args[*]}'); then
 oldns=$(printf '%s' "$existing" | tr ' ' '\n' | sed -n 's/^--namespace=//p')
 if [ -n "$oldns" ] && [ "$oldns" != "$ns" ]; then
   echo "Existing installation manages $oldns. Refusing to orphan its Workers." >&2
   exit 1
 fi
 oldworker=$(printf '%s' "$existing" | tr ' ' '\n' | sed -n 's/^--worker-image=//p')
 oldpins=$(printf '%s' "$existing" | tr ' ' '\n' | sed -n 's/^--compatible-worker-images=//p')
else
 exit 1
fi
# The previous controller may already have started retiring several Workers
# under a deleting owner. Finish those operations before changing the CRDs,
# admission rules or leader. The new controller cannot reconstruct consent.
if [ -n "$existing" ]; then
 terminating=$(kubectl -n "$ns" get workersets.pilot.kuasar-sandbox.io -o 'go-template={{range .items}}{{if .metadata.deletionTimestamp}}{{.metadata.name}} {{end}}{{end}}')
 if [ -n "$terminating" ]; then
  echo "Finish deleting these WorkerSets with the installed controller before upgrading: $terminating" >&2
  exit 1
 fi
fi
# A legacy helper checks only the set and ordinal. New generations require
# the directory guard supplied by this operator build.
helper=${HELPER_IMAGE:-$PILOT_IMAGE}
if [ "${helper##*@}" != "${PILOT_IMAGE##*@}" ]; then
 echo "HELPER_IMAGE must mirror the current PILOT_IMAGE digest" >&2
 exit 1
fi
# Registry mirrors can rename the repository but must preserve the manifests.
if [ -s images.env ]; then
 expected_worker=$(sed -n 's/^WORKER_IMAGE=.*@//p' images.env)
 expected_operator=$(sed -n 's/^PILOT_IMAGE=.*@//p' images.env)
 if [ "${WORKER_IMAGE##*@}" != "$expected_worker" ] || [ "${PILOT_IMAGE##*@}" != "$expected_operator" ]; then
  echo "Image pair differs from the qualified release. Use the matching installation archive." >&2
  exit 1
 fi
fi
pins=$(printf '%s\n' "$oldworker" "$oldpins" "${COMPATIBLE_WORKER_IMAGES:-}" | tr ',' '\n' | awk -v current="$WORKER_IMAGE" 'NF && $0 != current && !seen[$0]++{print}' | paste -sd, -)
case "$pins" in *[!a-zA-Z0-9._:@/,-]*) echo "Invalid compatibility list" >&2; exit 1;; esac
for image in "$PILOT_IMAGE" "$WORKER_IMAGE" "$helper" $(echo "$pins" | tr ',' ' '); do
 printf '%s\n' "$image" | grep -Eq '^[a-zA-Z0-9._:/-]+@sha256:[0-9a-f]{64}$' || { echo "Use a pinned image with a qualified manifest digest" >&2; exit 1; }
 case "$image" in *[!a-zA-Z0-9._:@/-]*) echo "Invalid image name" >&2; exit 1;; esac
done
umask 077
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
for n in pilot-system "$ns"; do
 kubectl create namespace "$n" --dry-run=client -o yaml | kubectl apply -f -
done
kubectl apply -f crds.yaml
kubectl wait --for=condition=Established --timeout=60s crd/workersets.pilot.kuasar-sandbox.io crd/workers.pilot.kuasar-sandbox.io
if ! kubectl get secret pilot-admission-tls -n pilot-system >/dev/null 2>&1; then
 openssl req -x509 -newkey rsa:3072 -nodes -days 365 -keyout "$tmp/tls.key" -out "$tmp/tls.crt" \
  -subj /CN=pilot-admission.pilot-system.svc -addext subjectAltName=DNS:pilot-admission.pilot-system.svc
 kubectl create secret tls pilot-admission-tls -n pilot-system --cert="$tmp/tls.crt" --key="$tmp/tls.key"
fi
sed -e "s|QUALIFIED_IMAGES|$pins|g" -e "s|MANAGED_NAMESPACE|$ns|g" -e "s|PILOT_IMAGE|$PILOT_IMAGE|g" -e "s|HELPER_IMAGE|$helper|g" -e "s|WORKER_IMAGE|$WORKER_IMAGE|g" operator.yaml | kubectl apply -f -
kubectl rollout status deployment/pilot-operator -n pilot-system --timeout=180s
# Read one Secret version, including the old or staged trust anchor.
kubectl get secret pilot-admission-tls -n pilot-system -o 'go-template={{with index .data "previous.crt"}}{{.}}{{end}}{{"\n"}}{{index .data "tls.crt"}}{{"\n"}}{{with index .data "next.crt"}}{{.}}{{end}}{{"\n"}}' >"$tmp/chain"
while read -r pair; do
 [ -z "$pair" ] || printf '%s' "$pair" | openssl base64 -d -A
done <"$tmp/chain" >"$tmp/trust"
ca=$(openssl base64 -A -in "$tmp/trust")
test -n "$ca"
sed -e "s|MANAGED_NAMESPACE|$ns|g" -e "s|CA_BUNDLE|$ca|g" admission.yaml | kubectl apply -f -
