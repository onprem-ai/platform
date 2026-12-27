# Runs one set of virtual machines, with the network between them.
FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates cloud-image-utils curl iproute2 iptables netcat-openbsd openssh-client openssl procps qemu-system-x86 qemu-utils socat tinyproxy \
 && rm -rf /var/lib/apt/lists/*
