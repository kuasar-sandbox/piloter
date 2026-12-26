# SPDX-License-Identifier: Apache-2.0
FROM scratch
COPY --chmod=0755 bin/pilot-ctl /pilot-ctl
COPY bin/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
ENTRYPOINT ["/pilot-ctl"]
