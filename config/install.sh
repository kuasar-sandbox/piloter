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
 oldhelper=$(printf '%s' "$existing" | tr ' ' '\n' | sed -n 's/^--helper-image=//p')
else
 exit 1
fi
helper=${HELPER_IMAGE:-${oldhelper:-$PILOT_IMAGE}}
for image in "$PILOT_IMAGE" "$WORKER_IMAGE" "$helper"; do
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
ca=$(kubectl get secret pilot-admission-tls -n pilot-system -o 'jsonpath={.data.tls\.crt}')
test -n "$ca"
sed -e "s|MANAGED_NAMESPACE|$ns|g" -e "s|PILOT_IMAGE|$PILOT_IMAGE|g" -e "s|HELPER_IMAGE|$helper|g" -e "s|WORKER_IMAGE|$WORKER_IMAGE|g" operator.yaml | kubectl apply -f -
kubectl rollout status deployment/pilot-operator -n pilot-system --timeout=180s
sed -e "s|MANAGED_NAMESPACE|$ns|g" -e "s|CA_BUNDLE|$ca|g" admission.yaml | kubectl apply -f -
