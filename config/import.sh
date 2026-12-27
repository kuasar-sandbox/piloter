#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
set -eu
. "$(dirname "$0")/images.env"
ctrpilot() {
 if command -v k3s >/dev/null 2>&1; then
  k3s ctr "$@"
 else
  ctr -n k8s.io "$@"
 fi
}
dir=${1:-.}
for role in pilot-ctl node-infra; do
 if [ "$role" = pilot-ctl ]; then ref=$PILOT_IMAGE; else ref=$WORKER_IMAGE; fi
 archive="$dir/$role-linux-amd64.oci.tar.gz"
 test -f "$archive"
 gzip -t "$archive"
 gzip -dc "$archive" | ctrpilot images import --base-name "${ref%@*}" --digests -
 # Create a canonical name for CRI versions that only record tag references.
 if ! ctrpilot images ls -q | grep -Fxq "$ref"; then
  source=$(ctrpilot images ls | awk -v want="${ref#*@}" '$3==want {print $1;exit}')
  test -n "$source"
  ctrpilot images tag "$source" "$ref"
 fi
 ctrpilot images ls | awk -v ref="$ref" -v want="${ref#*@}" '$1==ref && $3==want {found=1} END{exit !found}'
done
