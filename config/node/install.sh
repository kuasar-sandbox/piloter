#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Explicit host installation, never run by deployment or the controller.
set -eu
cd "$(dirname "$0")/../.."
profile=/var/lib/kubelet/seccomp/kuasar/worker-v1.json
service=worker-device-plugin.service
test "$(uname -s)" = Linux && test "$(uname -m)" = x86_64 || {
    echo 'worker-v1 requires Linux amd64' >&2
    exit 1
}
test -d /var/lib/kubelet/device-plugins || { echo 'kubelet device plugin directory is missing' >&2; exit 1; }
sha256sum -c config/node/worker-v1.sha256
bin/worker-device-plugin --check
if test -e "$profile" && ! cmp -s config/node/worker-v1.json "$profile"; then
    echo "existing $profile differs, stop and review the node" >&2
    exit 1
fi
if systemctl is-active --quiet "$service"; then
    echo "stop $service during a planned node upgrade before replacing it" >&2
    exit 1
fi
install -d -m 0755 "$(dirname "$profile")"
if ! test -e "$profile"; then
    install -m 0644 config/node/worker-v1.json "$profile"
fi
install -m 0755 bin/worker-device-plugin /usr/local/bin/worker-device-plugin
install -m 0644 "config/node/$service" /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now "$service"
echo "Check kubelet registration and run a canary before admitting production Workers."
