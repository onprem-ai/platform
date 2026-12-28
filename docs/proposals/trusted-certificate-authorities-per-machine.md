# Docker Hub behind a TLS inspection proxy

[Machine trust](../architecture/certificate-management.md#registry-trust)
covers private registries. Docker uses the system trust store for Docker
Hub, so an administrator behind a TLS inspection proxy may also have to
install the authority there and restart Docker. The diagnostic explains
the manual step.

Should the platform mirror third-party control plane images on
`platform.registry.onprem.ai` so this extra step is unnecessary for
installing the control plane? A mirror still leaves model images that
come directly from Docker Hub. The other option considered was changing
the host trust store and restarting Docker, which would affect every
workload on the machine. Decide whether to retain the manual step, mirror
the images or revisit host trust management.
