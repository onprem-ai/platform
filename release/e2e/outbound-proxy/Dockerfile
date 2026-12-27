# One machine of the outbound proxy test: Ubuntu with systemd, Docker Engine and an
# administrator who may use sudo. Nothing of onprem.ai, no proxy and no certificate
# authority: the test sets those up as the guide says.
FROM ubuntu:24.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl dbus docker-compose-v2 docker.io \
    iproute2 iptables jq kmod openssl procps sudo systemd systemd-sysv tcpdump \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --create-home --shell /bin/bash administrator \
 && echo 'administrator ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/administrator
# Docker keeps its images in containerd's folder. Both must not lie on this image's own
# overlay file system: an overlay on an overlay cannot unpack an image.
VOLUME ["/var/lib/docker", "/var/lib/containerd"]
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
