# The virtual machine of the Rocky Linux test (steps.sh beside this file): qemu with
# KVM and the tool that writes cloud-init's seed. Nothing of the machine itself is in
# this image: the Rocky Linux cloud image is downloaded by its pinned digest and
# mounted, so the same image runs the test on a GitHub runner and on a developer's
# machine with /dev/kvm.
FROM ubuntu:24.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends cloud-image-utils qemu-system-x86 qemu-utils \
 && rm -rf /var/lib/apt/lists/*
