# Runs one set of virtual machines, with the network between them.
FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates cloud-image-utils curl iproute2 iptables openssh-client procps qemu-system-x86 qemu-utils \
 && rm -rf /var/lib/apt/lists/*
